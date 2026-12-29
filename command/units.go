package command

// The box command's units: the MCP servers the config's servers declare, each
// run in containers of its own (package unit), apart from the place. This file
// reads them from the config, reads their secrets from this process's
// environment and takes those out of it.

import (
	"errors"
	"fmt"
	"os"
	"regexp"

	"github.com/ChristopherDavenport/agentworkspace/container"

	"github.com/ChristopherDavenport/workspace-mcp/unit"
)

// boxServer is one server of the config's servers: a unit. Its secrets are the
// names of variables of this process's environment.
type boxServer struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Image       string            `json:"image"`
	Command     []string          `json:"command"`
	Env         map[string]string `json:"env,omitempty"`
	Secrets     []string          `json:"secrets,omitempty"`
	// Network names the hosts the unit may reach. None is no network.
	Network struct {
		Allow []string `json:"allow,omitempty"`
	} `json:"network,omitempty"`
	// Runtime is runsc (the default), kata or runc, and User the uid:gid, ""
	// being this process's.
	Runtime string `json:"runtime,omitempty"`
	User    string `json:"user,omitempty"`
	// Limits are the unit's limits; a zero field takes the package's default.
	Limits struct {
		CPUs        float64 `json:"cpus,omitempty"`
		MemoryBytes int64   `json:"memory_bytes,omitempty"`
		PIDs        int64   `json:"pids,omitempty"`
	} `json:"limits,omitempty"`
}

var (
	// pinnedImage is an image named by what it is: name@sha256:... or the
	// content id sha256:.... A tag could be moved to another program.
	pinnedImage = regexp.MustCompile(`^(?:[^@\s]+@)?sha256:[0-9a-f]{64}$`)
	// secretVariable is a variable's name.
	secretVariable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// checkServers refuses a server that holds secrets and names its image by a
// tag, and a secret given twice or by a name that is not a variable's. The
// rest is unit.New's to check.
func checkServers(servers []boxServer) error {
	for _, s := range servers {
		seen := map[string]bool{}
		for _, name := range s.Secrets {
			switch {
			case !secretVariable.MatchString(name):
				// The name is not said: it may be a value given by mistake.
				return fmt.Errorf("server %q: a secret is not a variable's name", s.Name)
			case seen[name]:
				return fmt.Errorf("server %q names the secret %s twice", s.Name, name)
			}
			seen[name] = true
		}
		if len(s.Secrets) > 0 && !pinnedImage.MatchString(s.Image) {
			return fmt.Errorf("server %q holds secrets, so its image %q must be named by digest (name@sha256:...) or by content id (sha256:...): a tag could be moved to another program after you chose it", s.Name, s.Image)
		}
	}
	return nil
}

// boxUnits are the units of servers, with each secret's value read from this
// process's environment, and each named variable then removed from it: the
// docker commands the maker and the units run, and anything else this command
// starts, inherit this process's environment, and none of them may hold a
// unit's secret but the one docker command that is given it for its container.
// It is called before anything is started. A variable that is not set, or is
// empty, is an error that names the server and the variable.
func boxUnits(servers []boxServer) ([]unit.Unit, error) {
	units := make([]unit.Unit, 0, len(servers))
	var named []string
	for _, s := range servers {
		u := unit.Unit{
			Name: s.Name, Description: s.Description, Image: s.Image, Command: s.Command, Env: s.Env,
			Hosts: s.Network.Allow, Runtime: container.Runtime(s.Runtime), User: s.User,
			Limits: container.Limits{CPUs: s.Limits.CPUs, MemoryBytes: s.Limits.MemoryBytes, PIDs: s.Limits.PIDs},
		}
		for _, name := range s.Secrets {
			v, ok := os.LookupEnv(name)
			if !ok || v == "" {
				return nil, fmt.Errorf("server %q: its secret %s is not set in the environment", s.Name, name)
			}
			if u.Secrets == nil {
				u.Secrets = map[string]unit.Secret{}
			}
			u.Secrets[name] = unit.Value(v)
			named = append(named, name)
		}
		units = append(units, u)
	}
	// Every unit's values are read first: two may name one variable.
	var errs []error
	for _, name := range named {
		errs = append(errs, os.Unsetenv(name))
	}
	return units, errors.Join(errs...)
}
