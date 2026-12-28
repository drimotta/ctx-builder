// Package contracts extracts normalized cross-boundary integration contracts
// (FFI ABI symbols, HTTP routes, CLI subprocess entrypoints, and DI container
// keys) from parsed source files so AST graph expansion can traverse across
// languages and repositories.
//
// Keeping contract extraction in one dedicated package avoids duplicating
// cross-cutting HTTP/FFI/CLI heuristics across all 12 language packs while
// remaining general-purpose across Go, Rust, Ruby, C, TypeScript/JS, Vue, and Python.
package contracts

import (
	"path"
	"regexp"
	"strings"
	"unicode"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
)

var (
	// FFI providers and consumers
	rustExternCFnRe  = regexp.MustCompile(`(?m)\bextern\s+"C"\s+fn\s+([a-zA-Z_][a-zA-Z0-9_]*)\b`)
	goCgoExportRe    = regexp.MustCompile(`(?m)^//export\s+([a-zA-Z_][a-zA-Z0-9_]*)\b`)
	rubyAttachFFIRe  = regexp.MustCompile(`(?:attach_function\s+:([a-zA-Z_][a-zA-Z0-9_]*)|\[['"]([a-z][a-z0-9]*(?:_[a-z0-9]+)+)['"]\]|sym\s*\(\s*['"]([a-z][a-z0-9]*(?:_[a-z0-9]+)+)['"]\s*\)|:([a-z][a-z0-9]*(?:_[a-z0-9]+)+)\s*,\s*\[)`)
	cFuncCallRe      = regexp.MustCompile(`\b([a-z][a-z0-9]*(?:_[a-z0-9]+)+)\s*\(`)
	pythonCTypesRe   = regexp.MustCompile(`\b(?:lib|cdll|ffi)\.([a-z][a-z0-9]*(?:_[a-z0-9]+)+)\b`)

	// HTTP route providers and consumers
	rubyRouteRe      = regexp.MustCompile(`(?m)\b(?:get|post|put|patch|delete)\s+['"](/[^'"]+)['"](?:\s*,\s*to:\s*['"]([^'"]+)['"])?`)
	goHTTPHandleRe   = regexp.MustCompile(`\b(?:HandleFunc|Handle|GET|POST|PUT|PATCH|DELETE)\s*\(\s*"(?:[A-Z]+\s+)?(/[^"]+)"`)
	cURICmpRe        = regexp.MustCompile(`(?:strcmp|strncmp)\s*\([^,]+,\s*"(/[^"]+)"`)
	jsHTTPClientRe   = regexp.MustCompile(`(?:\b(?:api|agent|client|http)\.(?:get|post|put|patch|delete|request)\s*\(\s*['"` + "`" + `](/[^'"` + "`" + `]+)['"` + "`" + `]|\bfetch\s*\(\s*['"` + "`" + `](/[^'"` + "`" + `]+)['"` + "`" + `])`)

	// CLI subprocess consumers
	cliExecStringRe  = regexp.MustCompile(`(?:Open3\.(?:capture[23]|popen[23])|exec\.Command|Command::new|subprocess\.(?:run|Popen|check_output)|execFile|spawn|ENV\.fetch)\s*\([^)]*?['"]([a-z][a-z0-9_-]{1,32})['"]`)

	// DI container consumers (Hanami / dry-auto_inject `include Deps["key"]`)
	rubyDepsRe       = regexp.MustCompile(`\bDeps\s*\[\s*['"]([a-zA-Z0-9_.:/-]+)['"]`)
)

// Extract inspects src and symbols for filePath and returns deduplicated,
// normalized Contract records attached to the owning symbol IDs.
// repoNameHint is an optional repository or binary directory name (e.g.
// "invoice-cli", "libtax") used to label CLI `main` entrypoints.
func Extract(
	filePath string,
	lang domain.Language,
	src []byte,
	symbols []domain.Symbol,
	repoNameHint string,
) []domain.Contract {
	if len(symbols) == 0 || len(src) == 0 {
		return nil
	}

	seen := make(map[string]bool)
	var out []domain.Contract
	add := func(symID domain.ID, dir domain.ContractDirection, proto domain.ContractProtocol, key string) {
		key = strings.TrimSpace(key)
		if symID.IsZero() || key == "" {
			return
		}
		dedup := string(symID) + "|" + string(dir) + "|" + string(proto) + "|" + key
		if seen[dedup] {
			return
		}
		seen[dedup] = true
		out = append(out, domain.Contract{
			SymbolID:  symID,
			Direction: dir,
			Protocol:  proto,
			Key:       key,
		})
	}

	sliceFor := func(s domain.Symbol) string {
		if s.StartByte >= 0 && s.EndByte > s.StartByte && s.EndByte <= len(src) {
			return string(src[s.StartByte:s.EndByte])
		}
		return s.Signature
	}

	// File-level Ruby Hanami/Rails action convention:
	// app/actions/<resource>/<action>.rb -> provides HTTP route token & action key.
	if lang == domain.LangRuby {
		extractRubyActionContracts(filePath, symbols, add)
	}

	for _, sym := range symbols {
		body := sliceFor(sym)

		// 1. FFI providers & consumers.
		switch lang {
		case domain.LangRust:
			if strings.Contains(body, `extern "C"`) {
				for _, m := range rustExternCFnRe.FindAllStringSubmatch(body, -1) {
					add(sym.ID, domain.ContractProvides, domain.ContractFFI, m[1])
				}
			}
		case domain.LangGo:
			if strings.Contains(sym.DocComment, "export ") || strings.Contains(body, "//export ") {
				for _, m := range goCgoExportRe.FindAllStringSubmatch(body, -1) {
					add(sym.ID, domain.ContractProvides, domain.ContractFFI, m[1])
				}
			}
		case domain.LangC:
			if strings.EqualFold(path.Ext(filePath), ".h") && sym.Kind == domain.SymbolFunction {
				if !strings.HasPrefix(strings.TrimSpace(sym.Signature), "static ") {
					add(sym.ID, domain.ContractProvides, domain.ContractFFI, sym.Name)
				}
			}
			if !strings.EqualFold(path.Ext(filePath), ".h") && sym.Kind == domain.SymbolFunction {
				for _, m := range cFuncCallRe.FindAllStringSubmatch(body, -1) {
					if isLikelyFFISymbol(m[1]) && m[1] != sym.Name {
						add(sym.ID, domain.ContractConsumes, domain.ContractFFI, m[1])
					}
				}
			}
		case domain.LangRuby:
			// Only scan Ruby files that actually load Fiddle or FFI so ordinary
			// hash indexing like `params["discount_cents"]` never emits FFI noise.
			if strings.Contains(string(src), "Fiddle") || strings.Contains(string(src), "FFI") {
				for _, m := range rubyAttachFFIRe.FindAllStringSubmatch(body, -1) {
					for _, cand := range m[1:] {
						if cand != "" && isLikelyFFISymbol(cand) {
							add(sym.ID, domain.ContractConsumes, domain.ContractFFI, cand)
						}
					}
				}
			}
		case domain.LangPython:
			for _, m := range pythonCTypesRe.FindAllStringSubmatch(body, -1) {
				if isLikelyFFISymbol(m[1]) {
					add(sym.ID, domain.ContractConsumes, domain.ContractFFI, m[1])
				}
			}
		}

		// 2. HTTP providers & consumers.
		switch lang {
		case domain.LangRuby:
			for _, m := range rubyRouteRe.FindAllStringSubmatch(body, -1) {
				if norm := NormalizeHTTPPath(m[1]); norm != "" {
					add(sym.ID, domain.ContractProvides, domain.ContractHTTP, norm)
				}
			}
		case domain.LangGo:
			for _, m := range goHTTPHandleRe.FindAllStringSubmatch(body, -1) {
				if norm := NormalizeHTTPPath(m[1]); norm != "" {
					add(sym.ID, domain.ContractProvides, domain.ContractHTTP, norm)
				}
			}
		case domain.LangC:
			for _, m := range cURICmpRe.FindAllStringSubmatch(body, -1) {
				if norm := NormalizeHTTPPath(m[1]); norm != "" {
					add(sym.ID, domain.ContractProvides, domain.ContractHTTP, norm)
				}
			}
		case domain.LangTypeScript, domain.LangVue:
			for _, m := range jsHTTPClientRe.FindAllStringSubmatch(body, -1) {
				rawPath := m[1]
				if rawPath == "" {
					rawPath = m[2]
				}
				if norm := NormalizeHTTPPath(rawPath); norm != "" {
					add(sym.ID, domain.ContractConsumes, domain.ContractHTTP, norm)
				}
			}
		}

		// 3. CLI binary providers & subprocess consumers.
		if (lang == domain.LangGo || lang == domain.LangRust || lang == domain.LangC) &&
			sym.Kind == domain.SymbolFunction && sym.Name == "main" &&
			!domain.IsTestFilePath(filePath) {
			if bin := inferBinaryName(filePath, repoNameHint); bin != "" {
				add(sym.ID, domain.ContractProvides, domain.ContractCLI, bin)
			}
		}
		for _, m := range cliExecStringRe.FindAllStringSubmatch(body, -1) {
			cand := strings.ToLower(m[1])
			if isLikelyCLIBinaryName(cand) {
				add(sym.ID, domain.ContractConsumes, domain.ContractCLI, cand)
			}
		}

		// 4. DI container providers & consumers (primarily Ruby Hanami / Dry).
		if lang == domain.LangRuby {
			if sym.Kind == domain.SymbolClass {
				if snake := toSnakeCase(sym.Name); snake != "" && len(snake) >= 3 {
					add(sym.ID, domain.ContractProvides, domain.ContractDI, snake)
				}
			}
			for _, m := range rubyDepsRe.FindAllStringSubmatch(body, -1) {
				depKey := strings.ToLower(strings.TrimSpace(m[1]))
				if idx := strings.LastIndexAny(depKey, "./"); idx >= 0 {
					depKey = depKey[idx+1:]
				}
				if depKey != "" {
					add(sym.ID, domain.ContractConsumes, domain.ContractDI, depKey)
				}
			}
		}
	}

	return out
}

// NormalizeHTTPPath canonicalizes HTTP route patterns and client request URLs
// into a shared comparable form (stripping query strings, leading `/api` prefix,
// and replacing path parameters like `:id`, `{id}`, `${id}` with `:*`).
func NormalizeHTTPPath(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexByte(s, '?'); idx >= 0 {
		s = s[:idx]
	}
	if !strings.HasPrefix(s, "/") {
		return ""
	}
	s = strings.TrimRight(s, "/")
	if s == "" || s == "/" || s == "/api" {
		return ""
	}
	s = strings.TrimPrefix(s, "/api")
	if s == "" || !strings.HasPrefix(s, "/") {
		return ""
	}

	parts := strings.Split(strings.TrimPrefix(s, "/"), "/")
	norm := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" {
			continue
		}
		if strings.HasPrefix(seg, ":") ||
			(strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}")) ||
			strings.Contains(seg, "${") ||
			strings.HasPrefix(seg, "*") ||
			isAllDigits(seg) {
			norm = append(norm, ":*")
			continue
		}
		norm = append(norm, strings.ToLower(seg))
	}
	if len(norm) == 0 {
		return ""
	}
	return "/" + strings.Join(norm, "/")
}

// extractRubyActionContracts derives RESTful HTTP provider keys for Hanami/Rails
// action classes (e.g. `app/actions/dps_schema/show.rb` -> `/dps_schema`,
// `app/actions/fiscal_statements/outcome.rb` -> `/fiscal_statements/:*/outcome`)
// so frontend HTTP calls link directly to the concrete action class rather than
// stopping at routes.rb.
func extractRubyActionContracts(
	filePath string,
	symbols []domain.Symbol,
	add func(domain.ID, domain.ContractDirection, domain.ContractProtocol, string),
) {
	normPath := strings.TrimPrefix(filePath, "./")
	const marker = "app/actions/"
	idx := strings.Index(normPath, marker)
	if idx < 0 {
		return
	}
	rel := strings.TrimSuffix(normPath[idx+len(marker):], ".rb")
	parts := strings.Split(rel, "/")
	if len(parts) != 2 {
		return
	}
	resource, action := parts[0], parts[1]

	var targetID domain.ID
	for _, s := range symbols {
		if s.Kind == domain.SymbolClass {
			targetID = s.ID
			break
		}
	}
	if targetID.IsZero() {
		return
	}

	switch action {
	case "index", "create":
		add(targetID, domain.ContractProvides, domain.ContractHTTP, "/"+resource)
	case "show", "update", "destroy":
		add(targetID, domain.ContractProvides, domain.ContractHTTP, "/"+resource)
		add(targetID, domain.ContractProvides, domain.ContractHTTP, "/"+resource+"/:*")
	default:
		add(targetID, domain.ContractProvides, domain.ContractHTTP, "/"+resource+"/:*/"+action)
	}
}

func inferBinaryName(filePath, repoNameHint string) string {
	norm := strings.TrimPrefix(filePath, "./")
	parts := strings.Split(norm, "/")
	for i, p := range parts {
		if p == "cmd" && i+1 < len(parts)-1 {
			return strings.ToLower(parts[i+1])
		}
	}
	if repoNameHint != "" && !strings.EqualFold(repoNameHint, "src") {
		return strings.ToLower(repoNameHint)
	}
	if len(parts) >= 2 && parts[0] != "src" {
		return strings.ToLower(parts[0])
	}
	return ""
}

func isLikelyFFISymbol(name string) bool {
	if len(name) < 4 || !strings.Contains(name, "_") {
		return false
	}
	switch {
	case strings.HasPrefix(name, "test_"),
		strings.HasPrefix(name, "mg_"),
		strings.HasPrefix(name, "pthread_"),
		strings.HasPrefix(name, "dispatch_"),
		strings.HasPrefix(name, "gtk_"),
		strings.HasPrefix(name, "g_"):
		return false
	}
	return true
}

func isLikelyCLIBinaryName(name string) bool {
	if len(name) < 3 {
		return false
	}
	switch name {
	case "env", "path", "home", "true", "false", "utf-8", "utf8", "json", "text", "stdin", "stdout", "stderr":
		return false
	}
	return strings.Contains(name, "-") || name == "tax" || strings.HasSuffix(name, "cli") || strings.HasSuffix(name, "ctl")
}

func toSnakeCase(s string) string {
	var b strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		if unicode.IsUpper(r) {
			if i > 0 && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}
