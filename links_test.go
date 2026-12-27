package github

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/qoryai/integrations/contracts"
)

// TestTheDescriptionLinksToCommitsOnGitHub pins the template of a commit's address, the
// link it gives once filled, and that links keeps the rules the schema does not express.
// The contract package has no function that fills a template, so the test fills it.
func TestTheDescriptionLinksToCommitsOnGitHub(t *testing.T) {
	d := Describe("dev")
	want := []Link{{System: "github.com", Template: "https://github.com/{collection_path}/commit/{path}"}}
	if !slices.Equal(d.Links, want) {
		t.Fatalf("links %+v, want %+v", d.Links, want)
	}
	const commit = "3e2d1c0b9a8f7e6d5c4b3a291807f6e5d4c3b2a1"
	link := strings.NewReplacer("{collection_path}", "shop/web", "{path}", commit).Replace(d.Links[0].Template)
	if want := "https://github.com/shop/web/commit/" + commit; link != want {
		t.Errorf("link %q, want %q", link, want)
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
