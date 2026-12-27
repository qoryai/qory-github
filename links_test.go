package github

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/qoryai/integrations/contracts"
)

// TestTheDescriptionLinksToCommitsOnGitHub pins the template of a commit's address and
// that links keeps the rules the schema does not express. The contract package has no
// function that fills a template, so the test makes no link.
func TestTheDescriptionLinksToCommitsOnGitHub(t *testing.T) {
	d := Describe("dev")
	want := []Link{{System: "github.com", Template: "https://github.com/{collection_path}/commit/{path}"}}
	if !slices.Equal(d.Links, want) {
		t.Errorf("links %+v, want %+v", d.Links, want)
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if err := contracts.CheckLinks(doc); err != nil {
		t.Error(err)
	}
}
