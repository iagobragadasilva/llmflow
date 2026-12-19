package cli

import (
	"strings"
	"testing"

	"capivaraflow/internal/service"
)

// Every command the service installer runs on the binary exists, as the
// command it means: "capi config" is a kind of infrastructure, so the
// installer must say "capi server config".
func TestInstallerCommandsExist(t *testing.T) {
	root := newRoot()
	for _, args := range [][]string{service.CmdConfigInit, service.CmdConfigValidate, service.CmdConfigShow, service.CmdKeygen} {
		cmd, rest, err := root.Find(args)
		if err != nil || len(rest) != 0 || cmd.CommandPath() != "capi "+strings.Join(args, " ") {
			t.Errorf("%v: found %q (rest %v) %v", args, cmd.CommandPath(), rest, err)
		}
	}
}
