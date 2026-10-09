package handlers

import (
	"fmt"
	"html/template"
	"log"
	"net/http"
	"strings"

	"github.com/roncofaber/chemres/internal/resolver"
)

type ResolveHandler struct {
	tmpl     *template.Template
	resolver resolver.Resolver
}

func NewResolveHandler(tmpl *template.Template, r resolver.Resolver) *ResolveHandler {
	return &ResolveHandler{tmpl: tmpl, resolver: r}
}

type resultData struct {
	resolver.CompoundResult
	SystemID string
}

func (h *ResolveHandler) renderResult(w http.ResponseWriter, res resolver.CompoundResult) {
	if err := h.tmpl.ExecuteTemplate(w, "result.html", resultData{
		CompoundResult: res,
		SystemID:       h.resolver.SystemID(),
	}); err != nil {
		log.Printf("template error: %v", err)
	}
}

func (h *ResolveHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	input := strings.TrimSpace(r.FormValue("input"))
	if input == "" {
		h.renderResult(w, resolver.CompoundResult{Error: "Input must not be empty."})
		return
	}
	if len(input) > maxInputLength {
		h.renderResult(w, resolver.CompoundResult{
			Error: fmt.Sprintf("Input exceeds the maximum length of %d characters.", maxInputLength),
		})
		return
	}
	ctx := resolver.WithClientIP(r.Context(), realClientIP(r))
	res, err := h.resolver.Resolve(ctx, input)
	if err != nil {
		h.renderResult(w, resolver.CompoundResult{Error: "Could not reach PubChem — please try again."})
		return
	}
	h.renderResult(w, res)
}
