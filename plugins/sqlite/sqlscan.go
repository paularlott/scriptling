package sqlite

import (
	"strings"
)

// sqlStatement is one statement found by scanSQL, with the parameter
// placeholders it uses.
type sqlStatement struct {
	text     string // the statement source, without the terminating ";"
	keyword  string // first keyword, upper case ("INSERT", "SELECT", ...)
	second   string // second keyword, upper case ("TO" in "ROLLBACK TO")
	qmarks   int    // anonymous "?" placeholders
	numbered int    // highest "?NNN" index
	named    []string
	// returning is set when the statement has a RETURNING clause, so a
	// DML statement produces rows.
	returning bool
}

// scanResult is a source text split into statements.
type scanResult struct {
	statements []sqlStatement
	// complete reports whether the text ends with a terminated statement,
	// as sqlite3_complete does: a trailing ";" outside quotes, comments and
	// trigger bodies.
	complete bool
}

// scanSQL splits SQL source into statements on ";" outside string literals,
// quoted identifiers, comments and CREATE TRIGGER bodies, and records each
// statement's placeholders. Statements holding only whitespace and comments
// are dropped. It follows the tokenizer rules sqlite3_complete uses.
func scanSQL(src string) scanResult {
	var res scanResult
	var cur sqlStatement
	start := 0
	words := 0        // significant word tokens seen in this statement
	sawToken := false // any significant token in this statement
	trigger := false  // inside CREATE [TEMP] TRIGGER
	triggerStage := 0 // 0 CREATE seen, 1 TEMP seen, 2 TRIGGER seen
	afterSemi := false
	endAfterSemi := false
	lastSignificantSemi := false

	finish := func(end int) {
		if sawToken {
			cur.text = strings.TrimSpace(src[start:end])
			res.statements = append(res.statements, cur)
		}
		cur = sqlStatement{}
		words = 0
		sawToken = false
		trigger = false
		triggerStage = 0
		afterSemi = false
		endAfterSemi = false
	}

	i := 0
	n := len(src)
	for i < n {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			i++
			continue
		case c == '-' && i+1 < n && src[i+1] == '-':
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		case c == '/' && i+1 < n && src[i+1] == '*':
			i += 2
			for i < n && !(src[i] == '*' && i+1 < n && src[i+1] == '/') {
				i++
			}
			i += 2
			if i > n {
				i = n
			}
			continue
		}

		if c == ';' {
			lastSignificantSemi = true
			if trigger {
				if endAfterSemi {
					finish(i)
					i++
					start = i
					continue
				}
				afterSemi = true
				endAfterSemi = false
				i++
				continue
			}
			finish(i)
			i++
			start = i
			continue
		}

		lastSignificantSemi = false
		sawToken = true
		switch {
		case c == '\'' || c == '"' || c == '`':
			i = skipQuoted(src, i, c)
			afterSemi, endAfterSemi = false, false
			continue
		case c == '[':
			for i < n && src[i] != ']' {
				i++
			}
			i++
			afterSemi, endAfterSemi = false, false
			continue
		case c == '?':
			i++
			j := i
			for j < n && src[j] >= '0' && src[j] <= '9' {
				j++
			}
			if j > i {
				num := 0
				for _, d := range src[i:j] {
					num = num*10 + int(d-'0')
					if num > 1<<20 {
						break
					}
				}
				cur.numbered = max(cur.numbered, num)
			} else {
				cur.qmarks++
			}
			i = j
			afterSemi, endAfterSemi = false, false
			continue
		case (c == ':' || c == '@' || c == '$') && i+1 < n && isIdentByte(src[i+1]):
			j := i + 1
			for j < n && isIdentByte(src[j]) {
				j++
			}
			cur.named = append(cur.named, src[i+1:j])
			i = j
			afterSemi, endAfterSemi = false, false
			continue
		case isIdentStart(c):
			j := i
			for j < n && isIdentByte(src[j]) {
				j++
			}
			word := strings.ToUpper(src[i:j])
			i = j
			words++
			switch words {
			case 1:
				cur.keyword = word
			case 2:
				cur.second = word
			}
			if word == "RETURNING" {
				cur.returning = true
			}
			// CREATE [TEMP|TEMPORARY] TRIGGER starts a body whose
			// statements end in ";" until a ";END;" sequence.
			if !trigger {
				switch {
				case words == 1 && word == "CREATE":
					triggerStage = 0
				case words == 2 && cur.keyword == "CREATE" && (word == "TEMP" || word == "TEMPORARY"):
					triggerStage = 1
				case cur.keyword == "CREATE" && word == "TRIGGER" && (words == 2 || (words == 3 && triggerStage == 1)):
					trigger = true
				}
			} else {
				endAfterSemi = afterSemi && word == "END"
				afterSemi = false
			}
			continue
		default:
			i++
			afterSemi, endAfterSemi = false, false
		}
	}
	res.complete = lastSignificantSemi && !trigger
	if sawToken {
		cur.text = strings.TrimSpace(src[start:])
		res.statements = append(res.statements, cur)
		res.complete = false
	}
	return res
}

// skipQuoted returns the index just past the quoted token starting at i; a
// doubled quote character is an escaped one.
func skipQuoted(src string, i int, quote byte) int {
	i++
	for i < len(src) {
		if src[i] == quote {
			if i+1 < len(src) && src[i+1] == quote {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return i
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}

func isIdentByte(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}
