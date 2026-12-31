package web

import (
	"os/exec"
	"testing"
)

// The console has no build step, so its functions are tested by Node reading
// them out of the page.
func TestConsole(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if out, err := exec.Command(node, "--test", "testdata/console.test.mjs").CombinedOutput(); err != nil {
		t.Errorf("node --test: %v\n%s", err, out)
	}
}
