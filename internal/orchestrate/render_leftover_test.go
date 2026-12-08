package orchestrate

import (
	"bytes"
	"strings"
	"testing"

	"github.com/mithro/go-claude-teleport/internal/session"
)

// A copy that an interrupted replacement left in a tree is not sent on
// without a word: the plan names it.
func TestPlanWarnsAboutReplacementLeftoversInTheTree(t *testing.T) {
	p := &Plan{Files: []session.FileEntry{
		{Root: "/home/u/proj", Rel: "a.go"},
		{Root: "/home/u/proj", Rel: "a.go.claude-teleport.new"},
		{Root: "/home/u/proj", Rel: "sub/b.go.claude-teleport.replaced"},
	}}
	var out bytes.Buffer
	p.renderFileSummary(&out)
	for _, want := range []string{"warning: 2 file(s)", "/home/u/proj/a.go.claude-teleport.new", "/home/u/proj/sub/b.go.claude-teleport.replaced", "sent like any other file"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the plan does not say %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	(&Plan{Files: p.Files[:1]}).renderFileSummary(&out)
	if strings.Contains(out.String(), "warning") {
		t.Errorf("a tree without such files is warned about:\n%s", out.String())
	}
}
