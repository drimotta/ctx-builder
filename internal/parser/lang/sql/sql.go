// Package sql implements a lightweight LanguagePack for SQL schema migrations
// and DDL files (.sql), extracting tables (with column lists), indexes, views,
// routines/triggers, ALTER TABLE statements, doc comments, and foreign-key edges
// while skipping noisy INSERT-only seed dumps.
package sql

import (
	"fmt"
	"regexp"
	"strings"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
)

var (
	createTableRe   = regexp.MustCompile(`(?is)^CREATE\s+(?:TEMP(?:ORARY)?\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z0-9_."` + "`" + `]+)`)
	createIndexRe   = regexp.MustCompile(`(?is)^CREATE\s+(?:UNIQUE\s+)?INDEX\s+(?:CONCURRENTLY\s+)?(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z0-9_."` + "`" + `]+)\s+ON\s+([A-Za-z0-9_."` + "`" + `]+)`)
	createViewRe    = regexp.MustCompile(`(?is)^CREATE\s+(?:OR\s+REPLACE\s+)?(?:MATERIALIZED\s+|TEMP(?:ORARY)?\s+)?VIEW\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z0-9_."` + "`" + `]+)`)
	createRoutineRe = regexp.MustCompile(`(?is)^CREATE\s+(?:OR\s+REPLACE\s+)?(?:FUNCTION|PROCEDURE|TRIGGER)\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z0-9_."` + "`" + `]+)`)
	alterTableRe    = regexp.MustCompile(`(?is)^ALTER\s+TABLE\s+(?:IF\s+EXISTS\s+)?([A-Za-z0-9_."` + "`" + `]+)`)
	referencesRe    = regexp.MustCompile(`(?i)\bREFERENCES\s+([A-Za-z0-9_."` + "`" + `]+)`)
	colDefRe        = regexp.MustCompile(`(?m)^\s*["` + "`" + `]?([A-Za-z_][A-Za-z0-9_]*)["` + "`" + `]?\s+[A-Za-z]`)
)

var sqlTableConstraintKeywords = map[string]bool{
	"PRIMARY": true, "FOREIGN": true, "UNIQUE": true, "CHECK": true,
	"CONSTRAINT": true, "WITHOUT": true, "STRICT": true,
}

// Pack extracts SQL DDL declarations, comments, and table reference edges.
type Pack struct{}

// New constructs a SQL LanguagePack.
func New() *Pack { return &Pack{} }

// Language returns domain.LangSQL.
func (p *Pack) Language() domain.Language { return domain.LangSQL }

// Extensions returns the SQL file extensions handled by this pack.
func (p *Pack) Extensions() []string { return []string{".sql"} }

// Parse extracts SQL DDL symbols (tables, indexes, views, routines, ALTER TABLE)
// and foreign-key/index edges while ignoring data-only INSERT/UPDATE seed scripts.
func (p *Pack) Parse(_ string, src []byte) (parser.ParseResult, error) {
	res := parser.ParseResult{Language: domain.LangSQL}
	lineStarts := computeLineStarts(src)
	stmts := splitSQLStatements(src)

	var skelLines []string
	for _, st := range stmts {
		trimmed := strings.TrimSpace(string(src[st.start:st.end]))
		if trimmed == "" {
			continue
		}
		stmtStart, body := stripLeadingSQLComments(src, st.start, st.end)
		if body == "" {
			continue
		}
		doc := extractPrecedingSQLComment(src, st.start, stmtStart)

		var (
			name, sig string
			kind      domain.SymbolKind
			refs      []string
			matched   bool
		)

		switch {
		case createTableRe.MatchString(body):
			m := createTableRe.FindStringSubmatch(body)
			name = cleanIdent(m[1])
			kind = domain.SymbolStruct
			cols := extractTableColumns(body)
			if len(cols) > 0 {
				sig = fmt.Sprintf("CREATE TABLE %s (%s)", name, strings.Join(cols, ", "))
			} else {
				sig = fmt.Sprintf("CREATE TABLE %s", name)
			}
			refs = extractForeignKeyRefs(body, name)
			matched = true

		case createIndexRe.MatchString(body):
			m := createIndexRe.FindStringSubmatch(body)
			name = cleanIdent(m[1])
			table := cleanIdent(m[2])
			kind = domain.SymbolFunction
			sig = fmt.Sprintf("CREATE INDEX %s ON %s", name, table)
			if table != "" {
				refs = append(refs, table)
			}
			matched = true

		case createViewRe.MatchString(body):
			m := createViewRe.FindStringSubmatch(body)
			name = cleanIdent(m[1])
			kind = domain.SymbolInterface
			sig = fmt.Sprintf("CREATE VIEW %s", name)
			matched = true

		case createRoutineRe.MatchString(body):
			m := createRoutineRe.FindStringSubmatch(body)
			name = cleanIdent(m[1])
			kind = domain.SymbolFunction
			sig = firstNonEmptyLine(body)
			matched = true

		case alterTableRe.MatchString(body):
			m := alterTableRe.FindStringSubmatch(body)
			table := cleanIdent(m[1])
			startLine := byteToLine(lineStarts, stmtStart)
			name = fmt.Sprintf("%s.alter_L%d", table, startLine)
			kind = domain.SymbolMethod
			sig = collapseWhitespace(body)
			if len(sig) > 160 {
				sig = sig[:160] + "..."
			}
			if table != "" {
				refs = append(refs, table)
			}
			matched = true
		}

		if !matched || name == "" {
			continue
		}

		raw := src[stmtStart:st.end]
		symIdx := len(res.Symbols)
		res.Symbols = append(res.Symbols, parser.ParsedSymbol{
			Symbol: domain.Symbol{
				Kind:          kind,
				Name:          name,
				QualifiedName: name,
				Signature:     sig,
				DocComment:    doc,
				StartLine:     byteToLine(lineStarts, stmtStart),
				EndLine:       byteToLine(lineStarts, st.end-1),
				StartByte:     stmtStart,
				EndByte:       st.end,
				ASTHash:       parser.ComputeASTHash(raw),
				TokenEstimate: parser.EstimateTokens(string(raw)),
			},
			ParentIndex: -1,
		})

		seenRef := map[string]bool{}
		for _, target := range refs {
			if target == "" || target == name || seenRef[target] {
				continue
			}
			seenRef[target] = true
			res.Edges = append(res.Edges, parser.RawEdge{
				FromSymbolIndex: symIdx,
				ToName:          target,
				Kind:            domain.EdgeReferencesType,
				Confidence:      1.0,
			})
		}

		if doc != "" {
			skelLines = append(skelLines, "-- "+strings.ReplaceAll(doc, "\n", "\n-- "))
		}
		skelLines = append(skelLines, sig+";")
	}

	if len(skelLines) > 0 {
		res.Skeleton = strings.Join(skelLines, "\n") + "\n"
	}
	return res, nil
}

type sqlSpan struct {
	start int
	end   int
}

// splitSQLStatements splits SQL source on top-level semicolons while respecting
// single-quoted strings, double-quoted identifiers, and -- / /* */ comments.
func splitSQLStatements(src []byte) []sqlSpan {
	var out []sqlSpan
	start := 0
	inSingle := false
	inDouble := false
	inLineComment := false
	inBlockComment := false

	for i := 0; i < len(src); i++ {
		c := src[i]
		next := byte(0)
		if i+1 < len(src) {
			next = src[i+1]
		}
		switch {
		case inLineComment:
			if c == '\n' {
				inLineComment = false
			}
		case inBlockComment:
			if c == '*' && next == '/' {
				inBlockComment = false
				i++
			}
		case inSingle:
			if c == '\'' {
				if next == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
		case inDouble:
			if c == '"' {
				if next == '"' {
					i++
				} else {
					inDouble = false
				}
			}
		default:
			if c == '-' && next == '-' {
				inLineComment = true
				i++
			} else if c == '/' && next == '*' {
				inBlockComment = true
				i++
			} else if c == '\'' {
				inSingle = true
			} else if c == '"' {
				inDouble = true
			} else if c == ';' {
				out = append(out, sqlSpan{start: start, end: i + 1})
				start = i + 1
			}
		}
	}
	if start < len(src) && strings.TrimSpace(string(src[start:])) != "" {
		out = append(out, sqlSpan{start: start, end: len(src)})
	}
	return out
}

func stripLeadingSQLComments(src []byte, start, end int) (int, string) {
	i := start
	for i < end {
		// Skip whitespace.
		for i < end && (src[i] == ' ' || src[i] == '\t' || src[i] == '\n' || src[i] == '\r') {
			i++
		}
		if i+1 < end && src[i] == '-' && src[i+1] == '-' {
			for i < end && src[i] != '\n' {
				i++
			}
			continue
		}
		if i+1 < end && src[i] == '/' && src[i+1] == '*' {
			i += 2
			for i+1 < end && !(src[i] == '*' && src[i+1] == '/') {
				i++
			}
			if i+1 < end {
				i += 2
			}
			continue
		}
		break
	}
	return i, strings.TrimSpace(string(src[i:end]))
}

func extractPrecedingSQLComment(src []byte, rawStart, stmtStart int) string {
	if stmtStart <= rawStart {
		return ""
	}
	prefix := strings.TrimSpace(string(src[rawStart:stmtStart]))
	if prefix == "" {
		return ""
	}
	var lines []string
	for _, line := range strings.Split(prefix, "\n") {
		trim := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trim, "--"):
			cleaned := strings.TrimSpace(strings.TrimPrefix(trim, "--"))
			if cleaned != "" {
				lines = append(lines, cleaned)
			}
		case strings.HasPrefix(trim, "/*"):
			cleaned := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(trim, "/*"), "*/"))
			if cleaned != "" {
				lines = append(lines, cleaned)
			}
		case strings.HasPrefix(trim, "*"):
			cleaned := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(trim, "*"), "*/"))
			if cleaned != "" {
				lines = append(lines, cleaned)
			}
		}
	}
	return strings.Join(lines, "\n")
}

func extractTableColumns(stmt string) []string {
	open := strings.IndexByte(stmt, '(')
	closeIdx := strings.LastIndexByte(stmt, ')')
	if open < 0 || closeIdx <= open {
		return nil
	}
	inner := stmt[open+1 : closeIdx]
	var cols []string
	seen := map[string]bool{}
	for _, m := range colDefRe.FindAllStringSubmatch(inner, -1) {
		col := m[1]
		if sqlTableConstraintKeywords[strings.ToUpper(col)] || seen[col] {
			continue
		}
		seen[col] = true
		cols = append(cols, col)
	}
	return cols
}

func extractForeignKeyRefs(stmt, selfTable string) []string {
	var refs []string
	for _, m := range referencesRe.FindAllStringSubmatch(stmt, -1) {
		target := cleanIdent(m[1])
		if target != "" && target != selfTable {
			refs = append(refs, target)
		}
	}
	return refs
}

func cleanIdent(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, `"`+"`")
	return s
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func computeLineStarts(src []byte) []int {
	starts := []int{0}
	for i, b := range src {
		if b == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

func byteToLine(lineStarts []int, offset int) int {
	lo, hi := 0, len(lineStarts)-1
	for lo <= hi {
		mid := (lo + hi) / 2
		if lineStarts[mid] <= offset {
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if hi < 0 {
		return 1
	}
	return hi + 1
}
