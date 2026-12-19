package service

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
)

// ErrNoSystemd is returned on machines without systemd running, such as a
// plain container image: there capivaraflow runs in the foreground (capi server start).
var ErrNoSystemd = errors.New(`this machine is not running systemd (a container?), so capivaraflow cannot be installed as a service.
Run it in the foreground instead and let the container runtime restart it:
  CAPIVARAFLOW_MASTER_KEY_FILE=/path/to/key capi server start --address 0.0.0.0`)

// HasSystemd reports whether systemd is the running init (sd_booted).
func HasSystemd() bool {
	fi, err := os.Stat("/run/systemd/system")
	return err == nil && fi.IsDir()
}

// Options are the choices of capivaraflow server service install. Address, Port and
// Docker only shape the first config.yaml; PublicPorts is kept once granted.
type Options struct {
	Address     string
	Port        int
	Docker      bool
	PublicPorts bool
	NoStart     bool
	Out         io.Writer
}

// Installer sets up or upgrades the service. Running it again changes only
// what differs, and restarts capivaraflow only then.
type Installer struct {
	Layout
	Options
	changed bool
	// socketChanged: capivaraflow.socket is new or lists other ports.
	socketChanged bool
}

func (in *Installer) say(format string, a ...any) {
	fmt.Fprintf(in.Out, "==> "+format+"\n", a...)
}

func (in *Installer) warn(format string, a ...any) {
	fmt.Fprintf(in.Out, "warning: "+format+"\n", a...)
}

// Install runs every step; self is the running binary, copied into Prefix.
func (in *Installer) Install(ctx context.Context, self string) error {
	if os.Geteuid() != 0 {
		return errors.New("run as root: sudo capi server service install")
	}
	if !HasSystemd() {
		return ErrNoSystemd
	}
	if in.Out == nil {
		in.Out = os.Stdout
	}
	steps := []func(context.Context) error{
		in.ensureUser,
		func(context.Context) error { return in.copyBinary(self) },
		in.link,
		in.writeConfig,
	}
	for _, s := range steps {
		if err := s(ctx); err != nil {
			return err
		}
	}
	encrypted, err := in.masterKey(ctx)
	if err != nil {
		return err
	}
	in.appArmor(ctx)
	in.userRanges(ctx)
	if err := in.units(ctx, encrypted); err != nil {
		return err
	}
	if err := run(ctx, "systemctl", "enable", "--now", "capivaraflow-update.path"); err != nil {
		in.warn("could not start capivaraflow-update.path; updates approved in the app will not install: %v", err)
	}
	if in.NoStart {
		in.say("Installed. Start it with: sudo capi server service start")
		return nil
	}
	if err := run(ctx, "systemctl", "enable", "capivaraflow.service"); err != nil {
		return err
	}
	_ = run(ctx, "systemctl", "enable", "capivaraflow.socket")
	if in.socketChanged {
		// The ports change hands: the service lets go of them, the socket
		// unit takes them, and the service gets them back from it.
		in.say("Starting capivaraflow")
		_ = run(ctx, "systemctl", "stop", "capivaraflow.service")
		if err := run(ctx, "systemctl", "restart", "capivaraflow.socket"); err != nil {
			in.warn("the ports are not kept open across restarts (capivaraflow.socket did not start): %v", err)
		}
		if err := run(ctx, "systemctl", "start", "capivaraflow.service"); err != nil {
			return err
		}
	} else if in.changed || run(ctx, "systemctl", "is-active", "--quiet", "capivaraflow.service") != nil {
		in.say("Starting capivaraflow")
		_ = run(ctx, "systemctl", "start", "capivaraflow.socket")
		if err := run(ctx, "systemctl", "restart", "capivaraflow.service"); err != nil {
			return err
		}
	} else {
		in.say("Nothing changed; capivaraflow keeps running.")
	}
	return nil
}

func (in *Installer) ensureUser(ctx context.Context) error {
	if _, err := user.Lookup(in.User); err != nil {
		in.say("Creating the system user %s", in.User)
		if err := run(ctx, "useradd", "--system", "--user-group", "--home-dir", in.Home(), "--no-create-home",
			"--shell", "/usr/sbin/nologin", "--comment", "capi server service", in.User); err != nil {
			return err
		}
		in.changed = true
	}
	uid, gid, err := ids(in.User)
	if err != nil {
		return err
	}
	for _, d := range []string{in.Prefix, in.Prefix + "/bin"} {
		if err := mkdir(d, 0o755, 0, 0); err != nil {
			return err
		}
	}
	for _, d := range []string{in.Data(), in.Home(), in.Data() + "/update"} {
		if err := mkdir(d, 0o750, uid, gid); err != nil {
			return err
		}
	}
	if in.Docker {
		if _, err := user.LookupGroup("docker"); err != nil {
			return errors.New("--docker given but there is no docker group (is Docker installed?)")
		}
		out, _ := exec.CommandContext(ctx, "id", "-nG", in.User).Output()
		if !strings.Contains(" "+strings.TrimSpace(string(out))+" ", " docker ") {
			if err := run(ctx, "usermod", "-aG", "docker", in.User); err != nil {
				return err
			}
			in.changed = true
		}
	}
	return nil
}

// The commands of the binary the installer runs; a test in internal/cli
// checks each one exists (capi config is a kind of infrastructure now).
var (
	CmdConfigInit     = []string{"server", "config", "init"}
	CmdConfigValidate = []string{"server", "config", "validate"}
	CmdConfigShow     = []string{"server", "config", "show"}
	CmdKeygen         = []string{"server", "keygen"}
)

// copyBinary puts this binary at Prefix/bin/capi, atomically.
func (in *Installer) copyBinary(self string) error {
	dst := in.Bin()
	if same(self, dst) {
		return nil
	}
	data, err := os.ReadFile(self)
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(dst); err == nil && bytes.Equal(old, data) {
		return nil
	}
	in.say("Installing the binary at %s", dst)
	if _, err := WriteIfChanged(dst, data, 0o755); err != nil {
		return err
	}
	// The binary was called capivaraflow before 0.1.50.
	_ = os.Remove(filepath.Join(filepath.Dir(dst), "capivaraflow"))
	in.changed = true
	return nil
}

// link puts the command on the PATH, for sudo too (which ignores profile
// scripts): one symlink, the only file outside Prefix.
func (in *Installer) link(context.Context) error {
	if err := os.Remove(OldProfile); err == nil {
		in.say("Replaced %s with the link %s", OldProfile, in.Link)
	}
	if t, err := os.Readlink(in.Link); err == nil && t == in.Bin() {
		return nil
	}
	if fi, err := os.Lstat(in.Link); err == nil && fi.Mode()&os.ModeSymlink == 0 {
		in.warn("%s is another file; left it alone (capivaraflow is at %s)", in.Link, in.Bin())
		return nil
	}
	_ = os.Remove(in.Link)
	return os.Symlink(in.Bin(), in.Link)
}

func (in *Installer) writeConfig(ctx context.Context) error {
	_, gid, err := ids(in.User)
	if err != nil {
		return err
	}
	// Installs before the rename to config.yaml used capivaraflow.yaml.
	if _, err := os.Stat(in.Config()); errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(in.Prefix + "/capivaraflow.yaml"); err == nil {
			in.say("Renaming %s/capivaraflow.yaml to %s", in.Prefix, in.Config())
			if err := os.Rename(in.Prefix+"/capivaraflow.yaml", in.Config()); err != nil {
				return err
			}
			in.changed = true
		}
	}
	// Written once, by the binary, so every key is there with its explanation;
	// later installs leave the administrator's edits alone.
	if _, err := os.Stat(in.Config()); errors.Is(err, os.ErrNotExist) {
		in.say("Writing %s", in.Config())
		engine := "auto"
		if in.Docker {
			engine = "docker"
		}
		cmd := exec.CommandContext(ctx, in.Bin(), append(CmdConfigInit, "-o", in.Config())...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "CAPIVARAFLOW_ADDRESS=" + in.Address,
			"CAPIVARAFLOW_PORT=" + strconv.Itoa(in.Port), "CAPIVARAFLOW_DATA_DIR=" + in.Data(), "CAPIVARAFLOW_CONTAINER_ENGINE=" + engine}
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("config init: %v: %s", err, out)
		}
		if err := chownMode(in.Config(), 0, gid, 0o640); err != nil {
			return err
		}
		in.changed = true
	}
	if _, err := os.Stat(in.EnvFile()); errors.Is(err, os.ErrNotExist) {
		in.say("Writing %s (for secrets)", in.EnvFile())
		if err := os.WriteFile(in.EnvFile(), []byte(EnvTemplate), 0o640); err != nil {
			return err
		}
		if err := chownMode(in.EnvFile(), 0, gid, 0o640); err != nil {
			return err
		}
		in.changed = true
	}
	if out, err := exec.CommandContext(ctx, in.Bin(), append(CmdConfigValidate, in.Config())...).CombinedOutput(); err != nil {
		in.warn("%s\nfix %s, then: sudo capi server service restart", strings.TrimSpace(string(out)), in.Config())
	}
	return nil
}

// masterKey creates the key once, piped straight from capi server keygen into
// systemd-creds, so it never touches the disk in clear text.
func (in *Installer) masterKey(ctx context.Context) (encrypted bool, err error) {
	if exists(KeyEncrypted) {
		return true, nil
	}
	if exists(KeyPlain) {
		return false, nil
	}
	key, err := exec.CommandContext(ctx, in.Bin(), CmdKeygen...).Output()
	if err != nil {
		return false, fmt.Errorf("keygen: %w", err)
	}
	if credsWork(ctx) {
		in.say("Creating the master key (encrypted with systemd-creds)")
		if err := os.MkdirAll(filepath.Dir(KeyEncrypted), 0o700); err != nil {
			return false, err
		}
		cmd := exec.CommandContext(ctx, "systemd-creds", "encrypt", "--name=master_key", "-", KeyEncrypted)
		cmd.Stdin = bytes.NewReader(key)
		if out, err := cmd.CombinedOutput(); err != nil {
			return false, fmt.Errorf("systemd-creds encrypt: %v: %s", err, out)
		}
		in.changed = true
		return true, os.Chmod(KeyEncrypted, 0o600)
	}
	in.warn("systemd-creds needs systemd 250 or newer; the master key is stored root-only, unencrypted.")
	if err := os.MkdirAll(filepath.Dir(KeyPlain), 0o700); err != nil {
		return false, err
	}
	in.changed = true
	return false, os.WriteFile(KeyPlain, key, 0o600)
}

func credsWork(ctx context.Context) bool {
	if _, err := exec.LookPath("systemd-creds"); err != nil {
		return false
	}
	out, err := exec.CommandContext(ctx, "systemctl", "--version").Output()
	if err != nil {
		return false
	}
	f := strings.Fields(string(out))
	if len(f) < 2 {
		return false
	}
	v, _ := strconv.Atoi(f[1])
	return v >= 250
}

// appArmor: Ubuntu 23.10+ blocks unprivileged user namespaces unless a
// profile allows them; the built-in container engine needs them.
func (in *Installer) appArmor(ctx context.Context) {
	if !exists("/proc/sys/kernel/apparmor_restrict_unprivileged_userns") {
		return
	}
	if _, err := exec.LookPath("apparmor_parser"); err != nil {
		return
	}
	wrote, err := WriteIfChanged(AppArmor, in.AppArmorFile(), 0o644)
	if err != nil {
		in.warn("could not write the AppArmor profile: %v", err)
		return
	}
	if wrote {
		in.say("Allowing user namespaces for capivaraflow (AppArmor profile)")
		if err := run(ctx, "apparmor_parser", "-r", AppArmor); err != nil {
			in.warn("could not load the AppArmor profile; containers may not start: %v", err)
		}
		in.changed = true
	}
}

// userRanges gives the service user 65536 subordinate ids (like rootless
// Podman) and installs newuidmap/newgidmap. Without them containers still
// run, with a single user.
func (in *Installer) userRanges(ctx context.Context) {
	if _, err := exec.LookPath("newuidmap"); err != nil {
		in.say("Installing newuidmap/newgidmap (user ranges for containers)")
		installed := false
		for _, pm := range [][]string{
			{"apt-get", "install", "-y", "-qq", "uidmap"},
			{"dnf", "install", "-y", "-q", "shadow-utils"},
			{"zypper", "--non-interactive", "install", "shadow"},
			{"apk", "add", "-q", "shadow-uidmap"},
		} {
			if _, err := exec.LookPath(pm[0]); err == nil {
				cmd := exec.CommandContext(ctx, pm[0], pm[1:]...)
				cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
				installed = cmd.Run() == nil
				break
			}
		}
		if !installed {
			in.warn("install newuidmap and newgidmap (package uidmap or shadow) for containers with many users.")
		}
		in.changed = true
	}
	files := []string{"/etc/subuid", "/etc/subgid"}
	var all []byte
	for _, f := range files {
		b, _ := os.ReadFile(f)
		all = append(append(all, b...), '\n')
	}
	start := FreeRange(all)
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if HasRange(b, in.User) {
			continue
		}
		in.say("Giving %s the ids %d-%d in %s", in.User, start, start+65535, f)
		fh, err := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			in.warn("%v", err)
			continue
		}
		if len(b) > 0 && b[len(b)-1] != '\n' {
			fmt.Fprintln(fh)
		}
		fmt.Fprintf(fh, "%s:%d:65536\n", in.User, start)
		fh.Close()
		in.changed = true
	}
}

// FreeRange is the first id from 100000 after every range in use in the
// given subuid/subgid contents.
func FreeRange(data []byte) int {
	m := 100000
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Split(strings.TrimSpace(sc.Text()), ":")
		if len(f) < 3 {
			continue
		}
		s, err1 := strconv.Atoi(f[1])
		n, err2 := strconv.Atoi(f[2])
		if err1 == nil && err2 == nil && s+n > m {
			m = s + n
		}
	}
	return m
}

// HasRange reports whether a subuid/subgid file has a line for name.
func HasRange(data []byte, name string) bool {
	for _, l := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(l, name+":") {
			return true
		}
	}
	return false
}

func (in *Installer) units(ctx context.Context, encrypted bool) error {
	// Binding :80/:443 is granted only when asked and kept when an earlier
	// install granted it, so upgrades never change it silently.
	old, _ := os.ReadFile(in.Unit())
	public := in.PublicPorts || HasPublicPorts(old)
	any := false
	oldSocket, _ := os.ReadFile(in.Socket())
	socket := in.SocketFile(in.Listens(ctx))
	in.socketChanged = !bytes.Equal(oldSocket, socket)
	for _, f := range []struct {
		path string
		data []byte
	}{
		{in.Unit(), in.UnitFile(encrypted, public)},
		{in.Socket(), socket},
		{in.UpdatePath(), in.UpdatePathFile()},
		{in.UpdateUnit(), in.UpdateUnitFile()},
	} {
		wrote, err := WriteIfChanged(f.path, f.data, 0o644)
		if err != nil {
			return err
		}
		if wrote {
			in.say("Wrote %s", f.path)
			any = true
		}
	}
	if any {
		in.changed = true
		return run(ctx, "systemctl", "daemon-reload")
	}
	return nil
}

// WriteIfChanged replaces file atomically when data differs; true when it
// wrote.
func WriteIfChanged(file string, data []byte, mode os.FileMode) (bool, error) {
	if old, err := os.ReadFile(file); err == nil && bytes.Equal(old, data) {
		return false, nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".capivaraflow-install.*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return false, err
	}
	return true, os.Rename(tmp.Name(), file)
}

func run(ctx context.Context, name string, args ...string) error {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func ids(name string) (int, int, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, 0, err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	return uid, gid, nil
}

func mkdir(d string, mode os.FileMode, uid, gid int) error {
	if err := os.MkdirAll(d, mode); err != nil {
		return err
	}
	return chownMode(d, uid, gid, mode)
}

func chownMode(p string, uid, gid int, mode os.FileMode) error {
	if err := os.Chown(p, uid, gid); err != nil {
		return err
	}
	return os.Chmod(p, mode)
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func same(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	return err1 == nil && err2 == nil && ra == rb
}
