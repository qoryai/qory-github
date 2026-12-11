package github

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/qoryai/integrations/contracts"
)

// limits are what Qory Apiary takes, read from the integrations contract's schemas
// themselves, so the adapter and the contract cannot drift apart: the most characters of
// each text and ref, Unicode code points as JSON Schema counts them, the most labels, the
// most entries of each request, and the pattern the system of a target's address fits.
type limits struct {
	ref, url, title, body, name, label, labels, stateReason, path int
	items, comments, collections                                  int
	system                                                        *regexp.Regexp
	// urlShape is the pattern of an address, $defs.url, and seen the limits of a change
	// of POST /v1/changes-seen.
	urlShape *regexp.Regexp
	seen     seenLimits
}

// seenLimits are the limits of POST /v1/changes-seen: the most changes of a request,
// the most characters of a title, the most links, addresses and texts of a change, the
// most characters of a text, of a write_path or a base_ref, and of an author_name.
type seenLimits struct {
	changes, title, links, urls, texts, text, writePath, authorName int
}

// contractLimits are the limits, read once. The schemas are embedded in the contracts
// package, so a limit missing from them is the program's fault, and it panics.
var contractLimits = sync.OnceValue(func() limits {
	defs := schema("definitions.schema.json", "$defs")
	change := schema("changes-seen.schema.json", "$defs", "change", "properties")
	return limits{
		ref:         number(defs, "ref", "maxLength"),
		url:         number(defs, "url", "maxLength"),
		title:       number(defs, "title", "maxLength"),
		body:        number(defs, "body", "maxLength"),
		name:        number(defs, "person", "properties", "name", "maxLength"),
		label:       number(defs, "labels", "items", "maxLength"),
		labels:      number(defs, "labels", "maxItems"),
		stateReason: number(defs, "state_reason", "maxLength"),
		path:        number(defs, "address_path", "maxLength"),
		system:      regexp.MustCompile(text(defs, "system", "pattern")),
		items:       number(schema("source-items.schema.json", "properties"), "items", "maxItems"),
		comments:    number(schema("source-item-comments.schema.json", "properties"), "comments", "maxItems"),
		collections: number(schema("source-collections.schema.json", "properties"), "collections", "maxItems"),
		urlShape:    regexp.MustCompile(text(defs, "url", "pattern")),
		seen: seenLimits{
			changes:    number(schema("changes-seen.schema.json", "properties"), "changes", "maxItems"),
			title:      number(defs, "change_title", "maxLength"),
			links:      number(change, "links", "maxItems"),
			urls:       number(change, "urls", "maxItems"),
			texts:      number(change, "texts", "maxItems"),
			text:       number(change, "texts", "items", "maxLength"),
			writePath:  number(defs, "write_path", "maxLength"),
			authorName: number(change, "author_name", "maxLength"),
		},
	}
})

// schema is the member at path of the contract's schema name.
func schema(name string, path ...string) any {
	doc, err := contracts.Document(name)
	if err != nil {
		panic(err)
	}
	return member(doc, path...)
}

// member is the member at path of a schema's document.
func member(doc any, path ...string) any {
	for _, p := range path {
		m, ok := doc.(map[string]any)
		if !ok {
			panic(fmt.Sprintf("the contract's schema has no %v", path))
		}
		doc = m[p]
	}
	return doc
}

// number is the integer at path.
func number(doc any, path ...string) int {
	n, ok := member(doc, path...).(json.Number)
	if !ok {
		panic(fmt.Sprintf("the contract's schema has no number at %v", path))
	}
	i, err := n.Int64()
	if err != nil {
		panic(err)
	}
	return int(i)
}

// text is the string at path.
func text(doc any, path ...string) string {
	s, ok := member(doc, path...).(string)
	if !ok {
		panic(fmt.Sprintf("the contract's schema has no string at %v", path))
	}
	return s
}

// withoutNUL is s with every U+0000 dropped, since the integration contract refuses
// U+0000 in a text. U+0000 is one byte that is never part of another character's UTF-8
// encoding, so dropping it leaves valid UTF-8 valid.
func withoutNUL(s string) string { return strings.ReplaceAll(s, "\x00", "") }

// cut is s with every U+0000 dropped, see [withoutNUL], then cut to at most n
// characters, on a character's boundary, so the limit counts the text as sent. The
// contract never lets an adapter cut a text to make a request fit: a text is cut only
// when it is past its field's limit, which Qory Apiary would refuse, and every cut
// but one for changes seen is logged, as [fit] and [Cut] do. A cut title, body, filed_by.name, comment body or author.name is named
// in the item's or the comment's truncated, see [truncatedOf], and so is a label cut,
// or a label left out past the most an item has, as labels. A collection's title, cut,
// is logged only, since the contract's collection has no truncated. A state_reason is
// never cut: one past its limit is dropped, see [stateReason].
func cut(s string, n int) string {
	s = withoutNUL(s)
	i := 0
	for j := range s {
		if i == n {
			return s[:j]
		}
		i++
	}
	return s
}

// tooLong is whether s has more than n characters.
func tooLong(s string, n int) bool { return utf8.RuneCountInString(s) > n }
