package contracts_test

import (
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/contracts"
	"softwares.drimotta.dev/ctx-builder/internal/domain"
)

func TestExtractContracts_FFI_HTTP_CLI_And_DI(t *testing.T) {
	symID := domain.ID("01900000-0000-7000-8000-000000000010")

	hasContract := func(got []domain.Contract, dir domain.ContractDirection, proto domain.ContractProtocol, key string) bool {
		for _, c := range got {
			if c.Direction == dir && c.Protocol == proto && c.Key == key {
				return true
			}
		}
		return false
	}

	// 1. Rust FFI provider
	rustSrc := `#[no_mangle]
pub extern "C" fn nfse_sign_dps(req: *const c_char) -> i32 { 0 }`
	rustContracts := contracts.Extract("nfse-ffi/src/abi.rs", domain.LangRust, []byte(rustSrc), []domain.Symbol{
		{ID: symID, Kind: domain.SymbolFunction, Name: "nfse_sign_dps", StartByte: 0, EndByte: len(rustSrc)},
	}, "libnfse")
	if !hasContract(rustContracts, domain.ContractProvides, domain.ContractFFI, "nfse_sign_dps") {
		t.Fatalf("expected Rust FFI provides nfse_sign_dps, got %+v", rustContracts)
	}

	// 2. C FFI consumer + HTTP provider
	cSrc := `int agent_handle(const char *uri) {
  if (strcmp(uri, "/issue") == 0) return nfse_sign_dps(uri);
  return 0;
}`
	cContracts := contracts.Extract("src/agent.c", domain.LangC, []byte(cSrc), []domain.Symbol{
		{ID: symID, Kind: domain.SymbolFunction, Name: "agent_handle", StartByte: 0, EndByte: len(cSrc)},
	}, "nfse-agent")
	if !hasContract(cContracts, domain.ContractConsumes, domain.ContractFFI, "nfse_sign_dps") {
		t.Fatalf("expected C FFI consumes nfse_sign_dps, got %+v", cContracts)
	}
	if !hasContract(cContracts, domain.ContractProvides, domain.ContractHTTP, "/issue") {
		t.Fatalf("expected C HTTP provides /issue, got %+v", cContracts)
	}

	// 3. JS/Vue HTTP consumer + Ruby action HTTP provider
	jsSrc := `async function submit(id) {
  await api.post('/fiscal_statements/' + id + '/outcome')
  await api.get('/dps_schema')
  await agent.post('/issue')
}`
	jsContracts := contracts.Extract("src/views/StatementNewView.vue", domain.LangVue, []byte(jsSrc), []domain.Symbol{
		{ID: symID, Kind: domain.SymbolFunction, Name: "submit", StartByte: 0, EndByte: len(jsSrc)},
	}, "cascalho-web")
	if !hasContract(jsContracts, domain.ContractConsumes, domain.ContractHTTP, "/dps_schema") ||
		!hasContract(jsContracts, domain.ContractConsumes, domain.ContractHTTP, "/issue") {
		t.Fatalf("expected JS HTTP consumes /dps_schema and /issue, got %+v", jsContracts)
	}

	rbActionSrc := `class Outcome; def handle(req, res); end; end`
	rbActionContracts := contracts.Extract("app/actions/fiscal_statements/outcome.rb", domain.LangRuby, []byte(rbActionSrc), []domain.Symbol{
		{ID: symID, Kind: domain.SymbolClass, Name: "Outcome", StartByte: 0, EndByte: len(rbActionSrc)},
	}, "cascalho-server")
	if !hasContract(rbActionContracts, domain.ContractProvides, domain.ContractHTTP, "/fiscal_statements/:*/outcome") {
		t.Fatalf("expected Ruby action HTTP provides /fiscal_statements/:*/outcome, got %+v", rbActionContracts)
	}

	// 4. Go CLI provider + Ruby subprocess consumer + Ruby DI consumer
	goMainSrc := `package main
func main() {}`
	goContracts := contracts.Extract("cmd/tax/main.go", domain.LangGo, []byte(goMainSrc), []domain.Symbol{
		{ID: symID, Kind: domain.SymbolFunction, Name: "main", StartByte: 0, EndByte: len(goMainSrc)},
	}, "libtax")
	if !hasContract(goContracts, domain.ContractProvides, domain.ContractCLI, "tax") {
		t.Fatalf("expected Go CLI provides tax, got %+v", goContracts)
	}

	rbDISrc := `class Create
  include Deps["nfse"]
  def call
    Open3.capture3("invoice-cli")
  end
end`
	rbDIContracts := contracts.Extract("app/operations/create.rb", domain.LangRuby, []byte(rbDISrc), []domain.Symbol{
		{ID: symID, Kind: domain.SymbolClass, Name: "Create", StartByte: 0, EndByte: len(rbDISrc)},
	}, "cascalho-server")
	if !hasContract(rbDIContracts, domain.ContractConsumes, domain.ContractDI, "nfse") {
		t.Fatalf("expected Ruby DI consumes nfse, got %+v", rbDIContracts)
	}
	if !hasContract(rbDIContracts, domain.ContractConsumes, domain.ContractCLI, "invoice-cli") {
		t.Fatalf("expected Ruby CLI consumes invoice-cli, got %+v", rbDIContracts)
	}
}

func TestNormalizeHTTPPath(t *testing.T) {
	cases := map[string]string{
		"/api/dps_schema":                     "/dps_schema",
		"/fiscal_statements/:id/outcome":      "/fiscal_statements/:*/outcome",
		"/api/fiscal_statements/42/outcome?x": "/fiscal_statements/:*/outcome",
		"/fiscal_statements/${id}/danfse":     "/fiscal_statements/:*/danfse",
		"/issue":                              "/issue",
	}
	for in, want := range cases {
		if got := contracts.NormalizeHTTPPath(in); got != want {
			t.Errorf("NormalizeHTTPPath(%q) = %q, want %q", in, got, want)
		}
	}
}
