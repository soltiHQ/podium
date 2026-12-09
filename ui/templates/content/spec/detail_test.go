package spec

import (
	"bytes"
	"context"
	"html"
	"strings"
	"testing"

	restv1 "github.com/soltiHQ/control-plane/api/rest/v1"
	"github.com/soltiHQ/control-plane/internal/uikit/policy"
	"github.com/soltiHQ/control-plane/internal/uikit/routepath"
	"github.com/soltiHQ/control-plane/ui/templates/component/modal"
)

// A spec that an earlier version marked for deletion shows "Deleting…" and
// keeps its Delete, the one way left to remove it from the UI, while its edit
// and deploy stay hidden.
func TestDeletingSpecKeepsItsDelete(t *testing.T) {
	ts := restv1.RolloutSpec{Spec: restv1.Spec{ID: "spec-1", Name: "Spec", DeletionRequested: true}}
	var buf bytes.Buffer
	if err := Detail(ts, policy.SpecDetail{CanEdit: true, CanDeploy: true, CanDelete: true}).Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	markup := html.UnescapeString(buf.String())
	for _, want := range []string{"Deleting…", modal.OpenEvent("delete-spec"), `hx-delete="` + routepath.ApiSpecByID("spec-1") + `"`} {
		if !strings.Contains(markup, want) {
			t.Errorf("the deleting spec lacks %q", want)
		}
	}
	for _, hidden := range []string{modal.OpenEvent("deploy-spec"), routepath.PageSpecEditByID("spec-1")} {
		if strings.Contains(markup, hidden) {
			t.Errorf("the deleting spec offers %q", hidden)
		}
	}
}
