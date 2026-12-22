package filetree

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/anchore/stereoscope/pkg/file"
)

func TestRequiredLiteralDirSegments(t *testing.T) {
	tests := []struct {
		glob string
		want []string
	}{
		{glob: "**/missing/file.txt", want: []string{"missing"}},
		{glob: "**/alias5/**/file.txt", want: []string{"alias5"}},
		{glob: "/etc/ssl/*.pem", want: []string{"etc", "ssl"}},
		{glob: "**/{a,b}/file.txt", want: nil},
		{glob: "**/{a/mid/b,c}/file.txt", want: nil},
		{glob: "**/a/*/c/file.txt", want: []string{"a", "c"}},
		{glob: "**/dir/a/dir/file.txt", want: []string{"dir", "a"}},
		{glob: "**/a[0]/file.txt", want: nil},
		{glob: "**/a\\b/file.txt", want: nil},
		{glob: "file.txt", want: nil},
		{glob: "**/*", want: nil},
	}
	for _, tc := range tests {
		got := requiredLiteralDirSegments(tc.glob)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("requiredLiteralDirSegments(%q) = %v, want %v", tc.glob, got, tc.want)
		}
	}
}

func TestSearchByGlob_SymlinkFanoutPruningPreservesMatches(t *testing.T) {
	ft := New()
	idx := NewIndex()
	add := func(r *file.Reference, err error, typ file.Type) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		idx.Add(*r, file.Metadata{Type: typ})
	}

	r, err := ft.AddDir("/real")
	add(r, err, file.TypeDirectory)
	const nFiles = 40
	const nLinks = 40
	for i := 0; i < nFiles; i++ {
		r, err = ft.AddFile(file.Path(fmt.Sprintf("/real/d%d/file.txt", i)))
		add(r, err, file.TypeRegular)
	}
	for i := 0; i < nLinks; i++ {
		r, err = ft.AddSymLink(file.Path(fmt.Sprintf("/alias%d", i)), "/real")
		add(r, err, file.TypeSymLink)
	}
	// Chained symlink: /outer -> /mid -> /real
	r, err = ft.AddSymLink("/mid", "/real")
	add(r, err, file.TypeSymLink)
	r, err = ft.AddSymLink("/outer", "/mid")
	add(r, err, file.TypeSymLink)
	// Ancestor symlink on a link's parent: /parent-alias -> /box, /box/sub -> /real
	r, err = ft.AddDir("/box")
	add(r, err, file.TypeDirectory)
	r, err = ft.AddSymLink("/box/sub", "/real")
	add(r, err, file.TypeSymLink)
	r, err = ft.AddSymLink("/parent-alias", "/box")
	add(r, err, file.TypeSymLink)

	sc := NewSearchContext(ft, idx)

	// Negative query returns 0 refs.
	refs, err := sc.SearchByGlob("**/missing/file.txt")
	if err != nil || len(refs) != 0 {
		t.Fatalf("expected 0 refs for missing parent, got %d err=%v", len(refs), err)
	}
	// Real-path control.
	refs, err = sc.SearchByGlob("**/file.txt")
	if err != nil || len(refs) != nFiles {
		t.Fatalf("expected %d refs for real-path control, got %d err=%v", nFiles, len(refs), err)
	}
	// Symlink-only match.
	refs, err = sc.SearchByGlob("**/alias5/**/file.txt")
	if err != nil || len(refs) != nFiles {
		t.Fatalf("expected %d refs for symlink-only match, got %d err=%v", nFiles, len(refs), err)
	}
	if refs[0].RequestPath != "/alias5/d0/file.txt" {
		t.Fatalf("expected first match /alias5/d0/file.txt, got %s", refs[0].RequestPath)
	}
	// Chained directory symlink match.
	refs, err = sc.SearchByGlob("**/outer/d0/file.txt")
	if err != nil || len(refs) != 1 || refs[0].RequestPath != "/outer/d0/file.txt" {
		t.Fatalf("expected chained symlink match /outer/d0/file.txt, got %+v err=%v", refs, err)
	}
	// Ancestor symlink on a link's parent.
	refs, err = sc.SearchByGlob("**/parent-alias/sub/d0/file.txt")
	if err != nil || len(refs) != 1 || refs[0].RequestPath != "/parent-alias/sub/d0/file.txt" {
		t.Fatalf("expected ancestor symlink match /parent-alias/sub/d0/file.txt, got %+v err=%v", refs, err)
	}
	// Brace alternation must not be over-pruned.
	refs, err = sc.SearchByGlob("**/{missing,alias5}/d0/file.txt")
	if err != nil || len(refs) != 1 || refs[0].RequestPath != "/alias5/d0/file.txt" {
		t.Fatalf("expected brace match /alias5/d0/file.txt, got %+v err=%v", refs, err)
	}

	// Verify memoized candidateLinks skips all links for absent literal dir.
	scImpl := sc.(*searchContext)
	memo := newSearchMemo(*scImpl, "**/missing/file.txt")
	realNode, err := scImpl.tree.file("/real")
	if err != nil || !realNode.HasFileNode() {
		t.Fatalf("expected /real node, err=%v", err)
	}
	if got := memo.candidateLinks(realNode.FileNode.ID(), "/d0/file.txt", true); len(got) != 0 {
		t.Fatalf("expected 0 candidate links for absent literal dir, got %d", len(got))
	}
	memoAlias := newSearchMemo(*scImpl, "**/alias5/**/file.txt")
	if got := memoAlias.candidateLinks(realNode.FileNode.ID(), "/d0/file.txt", true); len(got) != 1 {
		t.Fatalf("expected exactly 1 candidate link for alias5, got %d", len(got))
	}
}
