// Package formatter renders packed ContextBundles as XML, Markdown, or JSON
// and formats diagnostic reports for `ctx-builder explain`.
package formatter

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"path"
	"strings"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/graph"
	"softwares.drimotta.dev/ctx-builder/internal/packer"
	"softwares.drimotta.dev/ctx-builder/internal/retriever"
)

// Format renders bundle in the requested format ("xml", "md", or "json").
func Format(bundle domain.ContextBundle, format string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "xml":
		return formatXML(bundle), nil
	case "md", "markdown":
		return formatMarkdown(bundle), nil
	case "json":
		raw, err := json.MarshalIndent(bundle, "", "  ")
		if err != nil {
			return "", fmt.Errorf("marshal json bundle: %w", err)
		}
		return string(raw) + "\n", nil
	default:
		return "", fmt.Errorf("unsupported output format %q (expected xml, md, or json)", format)
	}
}

func formatXML(b domain.ContextBundle) string {
	nameByID := symbolNameMap(b.Symbols)
	var out strings.Builder
	fmt.Fprintf(&out, `<context repo="%s" branch="%s" commit="%s" tokens="%d" budget="%d">`+"\n",
		xmlAttr(b.RepoRoot), xmlAttr(b.GitBranch), xmlAttr(b.GitCommit), b.TokenCount, b.TokenBudget)
	fmt.Fprintf(&out, "  <query><![CDATA[%s]]></query>\n", safeCDATA(b.Query))

	out.WriteString("  <map>\n")
	for _, s := range b.Symbols {
		fmt.Fprintf(&out, `    <entry symbol="%s" kind="%s" file="%s" lines="%d-%d" tier="%s" score="%.4f" reason="%s"/>`+"\n",
			xmlAttr(s.Symbol.QualifiedName), xmlAttr(string(s.Symbol.Kind)), xmlAttr(s.FilePath),
			s.Symbol.StartLine, s.Symbol.EndLine, xmlAttr(string(s.Tier)), s.Score, xmlAttr(s.Reason))
	}
	out.WriteString("  </map>\n")

	if len(b.Edges) > 0 {
		out.WriteString("  <edges>\n")
		for _, e := range b.Edges {
			from := nameByID[e.FromSymbolID]
			to := nameByID[e.ToSymbolID]
			if to == "" {
				to = e.ToName
			}
			fmt.Fprintf(&out, `    <edge from="%s" kind="%s" to="%s"/>`+"\n",
				xmlAttr(from), xmlAttr(string(e.Kind)), xmlAttr(to))
		}
		out.WriteString("  </edges>\n")
	}

	out.WriteString("  <symbols>\n")
	for _, s := range b.Symbols {
		fmt.Fprintf(&out, `    <symbol name="%s" file="%s" lines="%d-%d" tier="%s" reason="%s">`+"\n",
			xmlAttr(s.Symbol.QualifiedName), xmlAttr(s.FilePath), s.Symbol.StartLine, s.Symbol.EndLine,
			xmlAttr(string(s.Tier)), xmlAttr(s.Reason))
		fmt.Fprintf(&out, "<![CDATA[\n%s\n]]>\n", safeCDATA(s.Source))
		out.WriteString("    </symbol>\n")
	}
	out.WriteString("  </symbols>\n")

	if len(b.Skeletons) > 0 {
		out.WriteString("  <skeletons>\n")
		for _, sk := range b.Skeletons {
			fmt.Fprintf(&out, `    <skeleton file="%s" language="%s">`+"\n", xmlAttr(sk.FilePath), xmlAttr(string(sk.Language)))
			fmt.Fprintf(&out, "<![CDATA[\n%s\n]]>\n", safeCDATA(sk.Content))
			out.WriteString("    </skeleton>\n")
		}
		out.WriteString("  </skeletons>\n")
	}

	out.WriteString("</context>\n")
	return out.String()
}

func formatMarkdown(b domain.ContextBundle) string {
	nameByID := symbolNameMap(b.Symbols)
	var out strings.Builder
	out.WriteString("# Context Bundle\n\n")
	fmt.Fprintf(&out, "- **Repo**: `%s`\n", b.RepoRoot)
	if b.GitBranch != "" || b.GitCommit != "" {
		fmt.Fprintf(&out, "- **Git**: `%s` (`%s`)\n", b.GitBranch, b.GitCommit)
	}
	fmt.Fprintf(&out, "- **Tokens**: `%d / %d`\n\n", b.TokenCount, b.TokenBudget)

	out.WriteString("## Selected Symbols\n\n")
	for _, s := range b.Symbols {
		fmt.Fprintf(&out, "- `%s` (`%s:%d-%d`, tier=`%s`, score=`%.4f`, %s)\n",
			s.Symbol.QualifiedName, s.FilePath, s.Symbol.StartLine, s.Symbol.EndLine, s.Tier, s.Score, s.Reason)
	}
	out.WriteByte('\n')

	if len(b.Edges) > 0 {
		out.WriteString("## Dependency Graph\n\n")
		for _, e := range b.Edges {
			from := nameByID[e.FromSymbolID]
			to := nameByID[e.ToSymbolID]
			if to == "" {
				to = e.ToName
			}
			fmt.Fprintf(&out, "- `%s` --(%s)--> `%s`\n", from, e.Kind, to)
		}
		out.WriteByte('\n')
	}

	out.WriteString("## Code & Signatures\n\n")
	for _, s := range b.Symbols {
		lang := fenceLangForPath(s.FilePath)
		fmt.Fprintf(&out, "### `%s` (%s:%d-%d) [%s]\n\n", s.Symbol.QualifiedName, s.FilePath, s.Symbol.StartLine, s.Symbol.EndLine, s.Tier)
		fmt.Fprintf(&out, "```%s\n%s\n```\n\n", lang, s.Source)
	}

	if len(b.Skeletons) > 0 {
		out.WriteString("## File AST Skeletons\n\n")
		for _, sk := range b.Skeletons {
			fmt.Fprintf(&out, "### `%s`\n\n", sk.FilePath)
			fmt.Fprintf(&out, "```%s\n%s\n```\n\n", string(sk.Language), sk.Content)
		}
	}

	return out.String()
}

// FormatExplain renders a transparent diagnostic report showing lexical hints,
// hybrid vector + FTS5 rankings, graph expansion hops, packed tiers, and dropped cutoffs.
func FormatExplain(rawQuery string, ret retriever.Result, exp graph.ExpandedGraph, packed packer.Result) string {
	var out strings.Builder
	out.WriteString("=== ctx-builder explain ===\n")
	fmt.Fprintf(&out, "Query: %s\n", strings.TrimSpace(rawQuery))
	fmt.Fprintf(&out, "Budget: %d / %d tokens (symbols=%d, skeletons=%d, edges=%d, dropped=%d)\n",
		packed.Bundle.TokenCount, packed.Bundle.TokenBudget,
		len(packed.Bundle.Symbols), len(packed.Bundle.Skeletons), len(packed.Bundle.Edges), len(packed.Dropped))

	if len(ret.Hints.FilePaths) > 0 {
		fmt.Fprintf(&out, "Path hints: %s\n", strings.Join(ret.Hints.FilePaths, ", "))
	}
	if len(ret.Hints.Identifiers) > 0 {
		fmt.Fprintf(&out, "Identifier hints: %s\n", strings.Join(ret.Hints.Identifiers, ", "))
	}

	out.WriteString("\n--- Hybrid Retrieval Candidates (RRF) ---\n")
	for i, c := range ret.Candidates {
		if i >= 15 {
			break
		}
		fmt.Fprintf(&out, "%2d. %-42s  rrf=%.4f  vec=#%d(%.3f)  fts=#%d(%.2f)  path=+%.3f  ident=+%.3f  [%s]\n",
			i+1, c.Record.Symbol.QualifiedName, c.RRFScore, c.VecRank, c.VecScore, c.FTSRank, c.FTSScore, c.PathBoost, c.IdentBoost, c.Record.FilePath)
	}

	tierByID := make(map[domain.ID]domain.Tier, len(packed.Bundle.Symbols))
	for _, s := range packed.Bundle.Symbols {
		tierByID[s.Symbol.ID] = s.Tier
	}

	out.WriteString("\n--- Graph Expansion & Packing ---\n")
	for i, n := range exp.Nodes {
		status := "dropped"
		if tier, ok := tierByID[n.Record.Symbol.ID]; ok {
			status = string(tier)
		}
		fmt.Fprintf(&out, "%2d. [%-9s] hop=%d score=%.4f  %-40s (%s) — %s\n",
			i+1, status, n.Hop, n.Score, n.Record.Symbol.QualifiedName, n.Record.FilePath, n.Reason)
	}

	if len(packed.Dropped) > 0 {
		out.WriteString("\n--- Budget Cutoffs (Dropped) ---\n")
		for _, d := range packed.Dropped {
			fmt.Fprintf(&out, "  - %-40s (%s) score=%.4f — %s\n", d.QualifiedName, d.FilePath, d.Score, d.Reason)
		}
	}
	return out.String()
}

func symbolNameMap(symbols []domain.BundleSymbol) map[domain.ID]string {
	m := make(map[domain.ID]string, len(symbols))
	for _, s := range symbols {
		m[s.Symbol.ID] = s.Symbol.QualifiedName
	}
	return m
}

func xmlAttr(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func safeCDATA(s string) string {
	return strings.ReplaceAll(s, "]]>", "]]]]><![CDATA[>")
}

func fenceLangForPath(p string) string {
	switch strings.ToLower(path.Ext(p)) {
	case ".go":
		return "go"
	case ".rb", ".rake":
		return "ruby"
	case ".rs":
		return "rust"
	case ".ts", ".tsx":
		return "typescript"
	case ".js", ".jsx":
		return "javascript"
	case ".py":
		return "python"
	case ".templ":
		return "templ"
	case ".erb":
		return "erb"
	case ".haml":
		return "haml"
	case ".slim":
		return "slim"
	case ".jinja", ".jinja2", ".j2":
		return "jinja"
	case ".sql":
		return "sql"
	case ".css":
		return "css"
	case ".vue":
		return "vue"
	case ".c", ".h":
		return "c"
	case ".m":
		return "objc"
	default:
		return ""
	}
}
