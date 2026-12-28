package vue_test

import (
	"strings"
	"testing"

	"softwares.drimotta.dev/ctx-builder/internal/domain"
	"softwares.drimotta.dev/ctx-builder/internal/parser/lang/vue"
)

func TestVuePackExtractsScriptSetupTemplateEdgesAndAccurateOffsets(t *testing.T) {
	src := `<!-- SPDX-License-Identifier: AGPL-3.0-only -->
<!-- A new NFS-e: builds the DPS, previews it, and triggers agent signing. -->
<script setup>
import { issue } from '../lib/issuing.js'
import ModalDialog from '../components/ModalDialog.vue'

// Starts the signing flow inside the preview modal.
async function submitStatement() {
  return await issue()
}
</script>

<template>
  <ModalDialog @submit="submitStatement">
    <button @click="submitStatement">Submit</button>
  </ModalDialog>
</template>
`
	p := vue.New()
	res, err := p.Parse("src/views/StatementNewView.vue", []byte(src))
	if err != nil {
		t.Fatalf("Parse() error: %v", err)
	}
	if res.Language != domain.LangVue {
		t.Fatalf("Language = %q, want vue", res.Language)
	}

	byQN := make(map[string]domain.Symbol)
	for _, ps := range res.Symbols {
		byQN[ps.Symbol.QualifiedName] = ps.Symbol
	}

	comp, ok := byQN["StatementNewView"]
	if !ok {
		t.Fatalf("missing root StatementNewView symbol; got %+v", byQN)
	}
	if !strings.Contains(comp.DocComment, "triggers agent signing") {
		t.Fatalf("expected leading HTML doc comment on component, got %q", comp.DocComment)
	}
	if strings.Contains(comp.DocComment, "SPDX-License-Identifier") {
		t.Fatalf("expected SPDX line stripped from component doc, got %q", comp.DocComment)
	}

	fn, ok := byQN["StatementNewView.submitStatement"]
	if !ok {
		t.Fatalf("missing delegated script function StatementNewView.submitStatement; got %+v", byQN)
	}
	sliced := src[fn.StartByte:fn.EndByte]
	if !strings.HasPrefix(sliced, "async function submitStatement()") {
		t.Fatalf("remapped byte span mismatch: got %q", sliced)
	}
	if fn.StartLine != 8 {
		t.Fatalf("submitStatement StartLine = %d, want 8", fn.StartLine)
	}

	var hasModalRef, hasSubmitCall, hasIssueCall bool
	for _, e := range res.Edges {
		if e.Kind == domain.EdgeReferencesType && e.ToName == "ModalDialog" {
			hasModalRef = true
		}
		if e.Kind == domain.EdgeCalls && e.ToName == "submitStatement" {
			hasSubmitCall = true
		}
		if e.Kind == domain.EdgeCalls && e.ToName == "issue" {
			hasIssueCall = true
		}
	}
	if !hasModalRef || !hasSubmitCall || !hasIssueCall {
		t.Fatalf("expected ModalDialog ref (%v), submitStatement template call (%v), and issue script call (%v); edges=%+v",
			hasModalRef, hasSubmitCall, hasIssueCall, res.Edges)
	}
}
