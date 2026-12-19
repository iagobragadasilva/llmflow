package service

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Uninstall stops capivaraflow and its containers and removes the service and the
// binary. purge also deletes Prefix (data, config), the master key and the
// user: everything capivaraflow put on the machine.
func (l Layout) Uninstall(ctx context.Context, purge bool, out io.Writer) error {
	if os.Geteuid() != 0 {
		return errors.New("run as root: sudo capi server service uninstall")
	}
	say := func(f string, a ...any) { fmt.Fprintf(out, "==> "+f+"\n", a...) }
	if HasSystemd() {
		say("Stopping capivaraflow and its containers, removing the service")
		// Stopping leaves containers running (KillMode=process); end them too.
		_ = run(ctx, "systemctl", "kill", "--kill-who=all", "capivaraflow.service")
		_ = run(ctx, "systemctl", "disable", "--now", "capivaraflow.service", "capivaraflow.socket", "capivaraflow-update.path")
	}
	for _, f := range []string{l.Unit(), l.Socket(), l.UpdatePath(), l.UpdateUnit(), OldProfile} {
		_ = os.Remove(f)
	}
	if HasSystemd() {
		_ = run(ctx, "systemctl", "daemon-reload")
	}
	if exists(AppArmor) {
		_ = run(ctx, "apparmor_parser", "-R", AppArmor)
		_ = os.Remove(AppArmor)
	}
	if t, err := os.Readlink(l.Link); err == nil && t == l.Bin() {
		_ = os.Remove(l.Link)
	}
	if !purge {
		_ = os.RemoveAll(l.Prefix + "/bin")
		say("Kept %s (data and config) and the master key. Use --purge to delete them.", l.Prefix)
		return nil
	}
	say("Deleting %s, the master key and the %s user", l.Prefix, l.User)
	if err := os.RemoveAll(l.Prefix); err != nil {
		// A separately mounted data disk cannot be removed itself.
		fmt.Fprintf(out, "warning: kept what could not be removed under %s: %v\n", l.Prefix, err)
	}
	_ = os.Remove(KeyEncrypted)
	_ = os.Remove(KeyPlain)
	// The service's processes take a moment to end after the stop; userdel
	// refuses while any is left.
	for i := 0; i < 20 && run(ctx, "pgrep", "-u", l.User) == nil; i++ {
		if i == 10 {
			_ = run(ctx, "pkill", "-KILL", "-u", l.User)
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err := run(ctx, "userdel", l.User); err != nil {
		fmt.Fprintf(out, "warning: %v\n", err)
	}
	return nil
}

// Installed reports whether the service unit exists.
func (l Layout) Installed() bool { return exists(l.Unit()) }

// Systemctl runs systemctl on capivaraflow.service, showing its output.
func Systemctl(ctx context.Context, args ...string) error {
	if !HasSystemd() {
		return ErrNoSystemd
	}
	units := []string{"capivaraflow.service"}
	if len(args) > 0 && args[0] == "stop" {
		// Its ports too, or the next connection would start it again.
		units = append(units, "capivaraflow.socket")
	}
	cmd := exec.CommandContext(ctx, "systemctl", append(args, units...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// Endpoint is where the installed service listens, as the service sees its
// settings (config.yaml with capivaraflow.env on top), for health checks.
func (l Layout) Endpoint(ctx context.Context) string {
	vals := l.settings(ctx)
	host, port, scheme := vals["CAPIVARAFLOW_ADDRESS"], vals["CAPIVARAFLOW_PORT"], "http"
	if vals["CAPIVARAFLOW_TLS_CERT_FILE"] != "" {
		scheme = "https"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	if port == "" {
		port = "7731"
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return scheme + "://" + host + ":" + port
}

// Listens gives the addresses the installed service listens on: its own
// port and the public ones for routes, when they are set.
func (l Layout) Listens(ctx context.Context) []string {
	vals := l.settings(ctx)
	port := vals["CAPIVARAFLOW_PORT"]
	if port == "" {
		port = "7731"
	}
	out := []string{net.JoinHostPort(vals["CAPIVARAFLOW_ADDRESS"], port)}
	http, https := vals["CAPIVARAFLOW_HTTP_ADDR"], vals["CAPIVARAFLOW_HTTPS_ADDR"]
	if vals["CAPIVARAFLOW_ACME_ENABLED"] == "true" && http == "" && https == "" {
		http, https = ":80", ":443"
	}
	for _, a := range []string{http, https} {
		if a != "" {
			out = append(out, a)
		}
	}
	return out
}

// settings reads the installed service's settings (CAPIVARAFLOW_* names).
func (l Layout) settings(ctx context.Context) map[string]string {
	env := []string{"PATH=" + os.Getenv("PATH")}
	if f, err := os.Open(l.EnvFile()); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if k, _, ok := strings.Cut(line, "="); ok && validName(k) {
				env = append(env, line)
			}
		}
		f.Close()
	}
	cmd := exec.CommandContext(ctx, l.Bin(), append(CmdConfigShow, "-o", "env", "--config", l.Config())...)
	cmd.Env = env
	out, _ := cmd.Output()
	vals := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			vals[k] = strings.Trim(v, `"'`)
		}
	}
	return vals
}

func validName(k string) bool {
	if k == "" || (k[0] >= '0' && k[0] <= '9') {
		return false
	}
	for _, r := range k {
		if !(r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// Healthy waits up to wait for /api/v1/health to answer.
func Healthy(ctx context.Context, base string, wait time.Duration) bool {
	c := &http.Client{Timeout: 2 * time.Second, Transport: insecureTransport()}
	deadline := time.Now().Add(wait)
	for {
		req, _ := http.NewRequestWithContext(ctx, "GET", base+"/api/v1/health", nil)
		if res, err := c.Do(req); err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				return true
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		time.Sleep(time.Second)
	}
}
