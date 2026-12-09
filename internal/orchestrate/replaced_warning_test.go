package orchestrate

import (
	"strings"
	"testing"
)

// When a continue replaced files, install says once that updated files
// arrived and newly created ones did not; when it replaced none, nothing.
func TestReplacedWarning(t *testing.T) {
	if w := replacedWarning(0, "big-storage.example"); w != "" {
		t.Errorf("nothing was replaced, yet: %q", w)
	}
	w := replacedWarning(3, "big-storage.example")
	for _, want := range []string{"warning", "3 file(s)", "big-storage.example", "CREATED on the source", "inconsistent"} {
		if !strings.Contains(w, want) {
			t.Errorf("the warning does not say %q: %s", want, w)
		}
	}
	if strings.Contains(w, "\n") {
		t.Errorf("the warning is more than one line: %q", w)
	}
}
