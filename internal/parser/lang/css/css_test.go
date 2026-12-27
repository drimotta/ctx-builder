package css_test

import (
	"fmt"
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser"
	csspack "softwares.drimotta.dev/ctx-builder/internal/parser/lang/css"
)

const sampleCSS = `:root {
  --sky-vivid: #0ea5e9;
  --danger: #dc2626;
}

/* Action buttons for deleting or refreshing streaming players. */
.delete-button,
.refresh-button {
  width: 32px;
  height: 32px;
  color: var(--danger);
}

.streaming-open {
  display: inline-flex;
  color: var(--sky-vivid);
}

@keyframes repertorio-spin {
  to {
    transform: rotate(360deg);
  }
}

@media (max-width: 760px) {
  .delete-button,
  .streaming-open {
    width: 44px;
    height: 44px;
  }
}
`

func TestCSSPackExtractsRulesTokensKeyframesMediaAndSkeleton(t *testing.T) {
	pack := csspack.New()
	if pack.Language() != domain.LangCSS {
		t.Fatalf("Language() = %q, want css", pack.Language())
	}

	res, err := pack.Parse("cmd/repertorio/web/styles.css", []byte(sampleCSS))
	if err != nil {
		t.Fatalf("Parse() error: %v", err)
	}

	byName := make(map[string]parser.ParsedSymbol, len(res.Symbols))
	for _, s := range res.Symbols {
		byName[s.Symbol.QualifiedName] = s
	}

	rootSym, ok := byName[":root"]
	if !ok {
		t.Fatalf("missing :root symbol, got %v", keysOf(byName))
	}
	if !strings.Contains(rootSym.Symbol.Signature, "--sky-vivid") {
		t.Errorf("expected :root signature to list custom properties, got %q", rootSym.Symbol.Signature)
	}

	delSym, ok := byName[".delete-button, .refresh-button"]
	if !ok {
		t.Fatalf("missing .delete-button, .refresh-button rule, got %v", keysOf(byName))
	}
	if !strings.Contains(delSym.Symbol.DocComment, "deleting or refreshing streaming players") {
		t.Errorf("expected preceding CSS comment as doc, got %q", delSym.Symbol.DocComment)
	}

	if _, ok := byName[".streaming-open"]; !ok {
		t.Errorf("missing .streaming-open rule, got %v", keysOf(byName))
	}
	if _, ok := byName["@keyframes repertorio-spin"]; !ok {
		t.Errorf("missing @keyframes repertorio-spin symbol, got %v", keysOf(byName))
	}

	var hasMediaRule bool
	for qn := range byName {
		if strings.Contains(qn, "@media (max-width: 760px)") && strings.Contains(qn, ".streaming-open") {
			hasMediaRule = true
		}
	}
	if !hasMediaRule {
		t.Errorf("expected @media nested rule to be indexed, got %v", keysOf(byName))
	}

	if strings.Contains(res.Skeleton, "height: 32px;") {
		t.Errorf("expected skeleton to collapse CSS rule bodies:\n%s", res.Skeleton)
	}
	if !strings.Contains(res.Skeleton, ".streaming-open") || !strings.Contains(res.Skeleton, "{ /* ... */ }") {
		t.Errorf("expected skeleton to keep selectors and placeholder:\n%s", res.Skeleton)
	}
}

func TestCSSPackSkipsMinifiedAndVendoredIconStylesheets(t *testing.T) {
	pack := csspack.New()

	// Minified single-line CSS (>240 chars average line length).
	minified := strings.Repeat(".a{color:red;background:blue;margin:0;padding:0}", 20)
	resMin, err := pack.Parse("web/bundle.css", []byte(minified))
	if err != nil {
		t.Fatalf("Parse(minified) error: %v", err)
	}
	if len(resMin.Symbols) != 0 {
		t.Errorf("expected 0 symbols for minified CSS, got %d", len(resMin.Symbols))
	}

	// Oversized vendored icon font CSS (>128 KiB and >500 rules, like fontawesome.css).
	var vendor strings.Builder
	for i := 0; i < 3000; i++ {
		fmt.Fprintf(&vendor, ".fa-icon-%04d::before {\n  content: \"\\f000\";\n  display: inline-block;\n}\n", i)
	}
	resVend, err := pack.Parse("web/fontawesome.css", []byte(vendor.String()))
	if err != nil {
		t.Fatalf("Parse(vendor) error: %v", err)
	}
	if len(resVend.Symbols) != 0 {
		t.Errorf("expected 0 symbols for oversized vendored CSS, got %d", len(resVend.Symbols))
	}
}

func keysOf(m map[string]parser.ParsedSymbol) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
