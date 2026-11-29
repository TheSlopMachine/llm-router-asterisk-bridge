package harness

import "os/exec"

// ShippedState reports a CLI binary that ships in the image: ready when it
// exists and runs, failed otherwise.
func ShippedState(binary string) (State, string) {
	if _, err := exec.LookPath(binary); err != nil {
		return Failed, "the harness binary cannot run: " + err.Error()
	}
	return Ready, ""
}
