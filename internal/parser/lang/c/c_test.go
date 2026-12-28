package cpack_test

import (
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	cpack "softwares.drimotta.dev/ctx-builder/internal/parser/lang/c"
)

func TestCPackExtractsFunctionsStructsMacrosHeadersAndCalls(t *testing.T) {
	header := `/* SPDX-License-Identifier: GPL-3.0-only */
#ifndef NFSE_H
#define NFSE_H

#include <stdint.h>

/* The token refused the PIN. */
#define NFSE_ERR_PIN 3

/* A logged-in token session with the chosen key. */
typedef struct nfse_session nfse_session;

/* Signs and submits a DPS document. */
int nfse_sign_dps(nfse_session *session, const char *req_json, char **resp_json);

#endif
`
	impl := `/* SPDX-License-Identifier: GPL-3.0-only */
#include "server.h"
#include "nfse.h"

/* Handles one serialized HTTP request on port 1917. */
struct server {
    int port;
};

/* Dispatches an agent HTTP request and frees the response. */
static int handle(server *s, const char *body) {
    /* Serialize requests because only one smartcard is attached. */
    return agent_handle(s, body);
}
`
	p := cpack.New()

	hRes, err := p.Parse("include/nfse.h", []byte(header))
	if err != nil {
		t.Fatalf("Parse(nfse.h) error: %v", err)
	}
	if hRes.Language != domain.LangC {
		t.Fatalf("Language = %q, want c", hRes.Language)
	}
	hByName := make(map[string]domain.Symbol)
	for _, ps := range hRes.Symbols {
		hByName[ps.Symbol.Name] = ps.Symbol
	}
	for _, want := range []string{"NFSE_ERR_PIN", "nfse_session", "nfse_sign_dps"} {
		if _, ok := hByName[want]; !ok {
			t.Fatalf("header missing symbol %q; got %+v", want, hByName)
		}
	}
	if !strings.Contains(hByName["nfse_sign_dps"].DocComment, "Signs and submits") {
		t.Fatalf("expected doc comment on nfse_sign_dps, got %q", hByName["nfse_sign_dps"].DocComment)
	}

	cRes, err := p.Parse("src/server.c", []byte(impl))
	if err != nil {
		t.Fatalf("Parse(server.c) error: %v", err)
	}
	cByName := make(map[string]domain.Symbol)
	for _, ps := range cRes.Symbols {
		cByName[ps.Symbol.Name] = ps.Symbol
	}
	if _, ok := cByName["server"]; !ok {
		t.Fatalf("missing struct server; got %+v", cByName)
	}
	fn, ok := cByName["handle"]
	if !ok {
		t.Fatalf("missing function handle; got %+v", cByName)
	}
	if !strings.Contains(fn.DocComment, "Dispatches an agent HTTP request") {
		t.Fatalf("expected doc comment on handle, got %q", fn.DocComment)
	}
	if !strings.Contains(fn.RationaleComment, "only one smartcard") {
		t.Fatalf("expected leading body rationale comment on handle, got %q", fn.RationaleComment)
	}
	if !strings.Contains(cRes.Skeleton, "{ /* ... */ }") {
		t.Fatalf("expected body-stripped skeleton, got:\n%s", cRes.Skeleton)
	}

	var hasAgentCall bool
	for _, e := range cRes.Edges {
		if e.Kind == domain.EdgeCalls && e.ToName == "agent_handle" {
			hasAgentCall = true
		}
	}
	if !hasAgentCall {
		t.Fatalf("expected call edge to agent_handle, got %+v", cRes.Edges)
	}
}
