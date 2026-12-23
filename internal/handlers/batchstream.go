package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/roncofaber/chemres/internal/jobs"
	"github.com/roncofaber/chemres/internal/resolver"
)

// keepaliveInterval stays below the idle timeouts of the proxies in front of
// the app, which would otherwise drop a quiet stream.
const keepaliveInterval = 15 * time.Second

// exportResults drops the fields the CSV export does not use. Synonyms alone
// can push a few hundred compounds past the export size limit.
func exportResults(results []resolver.CompoundResult) []resolver.CompoundResult {
	out := slices.Clone(results)
	for i := range out {
		out[i].Synonyms = nil
		out[i].Suggestions = nil
	}
	return out
}

type BatchStreamHandler struct {
	tmpl     *template.Template
	resolver resolver.Resolver
	store    *jobs.Store
}

func NewBatchStreamHandler(tmpl *template.Template, r resolver.Resolver, store *jobs.Store) *BatchStreamHandler {
	return &BatchStreamHandler{tmpl: tmpl, resolver: r, store: store}
}

func (h *BatchStreamHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := r.URL.Query().Get("job")
	job, ok := h.store.Get(id)
	if !ok {
		http.NotFound(w, r)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	lastDone, lastGHS := -1, 0
	lastWrite := time.Now()

	for {
		select {
		case <-r.Context().Done():
			// The client never reconnects, so nobody will read the result.
			job.Cancel()
			return
		case <-ticker.C:
			snap := job.Snapshot()

			if snap.Done != lastDone {
				lastDone = snap.Done
				fmt.Fprintf(w, "event: progress\ndata: %d/%d\n\n", snap.Done, snap.Total)
				flusher.Flush()
				lastWrite = time.Now()
			}
			if snap.GHSDone != lastGHS {
				lastGHS = snap.GHSDone
				fmt.Fprintf(w, "event: ghs\ndata: %d/%d\n\n", snap.GHSDone, snap.GHSTotal)
				flusher.Flush()
				lastWrite = time.Now()
			}
			if time.Since(lastWrite) > keepaliveInterval {
				fmt.Fprint(w, ": keepalive\n\n")
				flusher.Flush()
				lastWrite = time.Now()
			}

			if !snap.Finished {
				continue
			}

			if snap.Err != nil {
				fmt.Fprintf(w, "event: error\ndata: Could not reach PubChem — please try again.\n\n")
				flusher.Flush()
				return
			}

			summary := batchSummary{Total: len(snap.Results)}
			hasRoles := false
			for _, res := range snap.Results {
				switch {
				case res.Status == resolver.StatusNotFound:
					summary.NotFound++
				case res.Status == resolver.StatusError || res.Error != "":
					summary.Errors++
				default:
					summary.Found++
				}
				if res.Role != "" {
					hasRoles = true
				}
			}
			jsonBytes, err := json.Marshal(exportResults(snap.Results))
			if err != nil {
				fmt.Fprintf(w, "event: error\ndata: Failed to encode results.\n\n")
				flusher.Flush()
				return
			}
			data := batchData{
				Results:     snap.Results,
				ResultsJSON: string(jsonBytes),
				Summary:     summary,
				SystemID:    h.resolver.SystemID(),
				HasRoles:    hasRoles,
			}
			var buf bytes.Buffer
			if err := h.tmpl.ExecuteTemplate(&buf, "batch_result.html", data); err != nil {
				fmt.Fprintf(w, "event: error\ndata: Failed to render results.\n\n")
				flusher.Flush()
				return
			}
			// SSE data fields cannot contain bare newlines — collapse to spaces.
			html := strings.NewReplacer("\r", " ", "\n", " ").Replace(buf.String())
			fmt.Fprintf(w, "event: done\ndata: %s\n\n", html)
			flusher.Flush()
			return
		}
	}
}
