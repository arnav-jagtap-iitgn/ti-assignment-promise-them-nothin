package main

import (
	"fmt"
	"os/exec"
	"strings"
)

// ---------------------------------------------------------------------------
// Container control for the disruptive scenarios.
//
// The harness needs to stop and start exactly two containers: app2 for the
// node-kill scenario, and postgres for the fail-closed scenario. That is the
// entire requirement.
//
// An earlier version took the command as a string from an environment variable,
// split it on whitespace and passed the pieces to exec.Command. That is a
// generic command-execution mechanism: anything on the process environment could
// choose what ran. It has been replaced with a closed set of four fully static
// invocations. There is no string parsing, no environment input, and no argument
// reaches exec.Command that is not a literal written here.
//
// Do not reintroduce a generic form. If another container ever needs
// controlling, add an explicit case below.
// ---------------------------------------------------------------------------

// composeAction is the closed set of operations the harness may perform.
type composeAction int

const (
	composeStop composeAction = iota
	composeStart
)

func (a composeAction) String() string {
	if a == composeStop {
		return "stop"
	}
	return "start"
}

// composeService is the closed set of containers the harness may control.
type composeService int

const (
	serviceApp2 composeService = iota
	servicePostgres
)

func (s composeService) String() string {
	if s == serviceApp2 {
		return "app2"
	}
	return "postgres"
}

// composeCmd builds the command for one (action, service) pair.
//
// Every branch passes only string literals to exec.Command. Returning the
// *exec.Cmd rather than running it keeps the construction testable: a unit test
// asserts the exact argv without executing anything.
func composeCmd(action composeAction, service composeService) (*exec.Cmd, error) {
	switch {
	case action == composeStop && service == serviceApp2:
		return exec.Command("docker", "compose", "stop", "app2"), nil
	case action == composeStart && service == serviceApp2:
		return exec.Command("docker", "compose", "start", "app2"), nil
	case action == composeStop && service == servicePostgres:
		return exec.Command("docker", "compose", "stop", "postgres"), nil
	case action == composeStart && service == servicePostgres:
		return exec.Command("docker", "compose", "start", "postgres"), nil
	default:
		return nil, fmt.Errorf("unsupported container operation: %s %s", action, service)
	}
}

// runCompose executes one of the four permitted operations and returns its
// combined output.
func runCompose(action composeAction, service composeService) (string, error) {
	cmd, err := composeCmd(action, service)
	if err != nil {
		return "", err
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// describeCompose renders the operation for the scenario report, so the output
// still says exactly what the harness did to the stack.
func describeCompose(action composeAction, service composeService) string {
	return fmt.Sprintf("docker compose %s %s", action, service)
}
