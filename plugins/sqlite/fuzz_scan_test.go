package sqlite

import (
	"strings"
	"testing"
)

// FuzzScanSQL checks the statement scanner the sqlite3 module uses for
// placeholder counting and complete_statement: it must not panic, and each
// statement it finds must be a piece of the source.
func FuzzScanSQL(f *testing.F) {
	for _, s := range []string{
		"select 1; select ?", "insert into t values (:a, :a, ?2)", "select ';'", `select "a;b" -- c;`,
		"/* ; */ select 1", "create trigger t after insert on u begin select 1; end;", "select $x, @y",
		"update t set a = 1 returning *", "", ";;", "'unterminated", "[br;acket]",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		res := scanSQL(src)
		for _, st := range res.statements {
			if !strings.Contains(src, st.text) {
				t.Fatalf("statement %q is not in the source %q", st.text, src)
			}
			if st.qmarks < 0 || st.numbered < 0 {
				t.Fatalf("negative placeholder count for %q", src)
			}
		}
	})
}
