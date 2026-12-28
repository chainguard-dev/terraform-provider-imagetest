//go:build !linux && !darwin

package dockerauth

import "os/exec"

// inProcessGroup leaves cmd as it is: elsewhere, cancellation kills only
// the helper itself.
func inProcessGroup(*exec.Cmd) {}
