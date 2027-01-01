package scan

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The same for every reproduce line, in both packages that write findings: most need a cluster to be
// produced, so the strings in the source are read instead.
func TestNoShellCommentInTheSource(t *testing.T) {
	comment := regexp.MustCompile(`(^|\s)#\s`)
	read := 0
	for _, dir := range []string{".", "../scenario"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			read++
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, file, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if s, err := strconv.Unquote(lit.Value); err == nil && comment.MatchString(s) {
						t.Errorf("%s: %q has a shell comment", fset.Position(lit.Pos()), s)
					}
				}
				return true
			})
		}
	}
	if read < 10 {
		t.Errorf("read %d files, want the sources of both packages", read)
	}
}
