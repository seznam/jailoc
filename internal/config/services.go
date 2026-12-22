package config

import (
	"fmt"
	"regexp"
	"strings"
)

// Service is a [[workspaces.<name>.services]] entry: a long-running program
// the workspace VM starts as the agent user and restarts when it exits.
type Service struct {
	// Name identifies the service in logs and on reload; unique within the
	// workspace.
	Name string `toml:"name"`
	// Command is the program and its arguments, looked up on the session
	// PATH. It is not run through a shell.
	Command []string `toml:"command"`
}

// serviceNameRe matches service names. They become part of the guest log
// file name, so they are restricted like workspace names.
var serviceNameRe = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)

// maxServices bounds the services of one workspace.
const maxServices = 16

// validateServices checks the services of one workspace.
func validateServices(services []Service) error {
	if len(services) > maxServices {
		return fmt.Errorf("services: at most %d services are allowed, got %d", maxServices, len(services))
	}
	seen := make(map[string]bool, len(services))
	for i, s := range services {
		if !serviceNameRe.MatchString(s.Name) {
			return fmt.Errorf("services[%d]: invalid name %q: use 1 to 63 lowercase letters, digits and dashes", i, s.Name)
		}
		if seen[s.Name] {
			return fmt.Errorf("services: name %q is listed twice", s.Name)
		}
		seen[s.Name] = true
		if len(s.Command) == 0 || s.Command[0] == "" {
			return fmt.Errorf("service %q: command must name a program", s.Name)
		}
		for _, arg := range s.Command {
			if strings.ContainsRune(arg, 0) {
				return fmt.Errorf("service %q: command contains a NUL byte", s.Name)
			}
		}
	}
	return nil
}
