package handlers

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/roncofaber/chemres/internal/jobs"
	"github.com/roncofaber/chemres/internal/resolver"
	"github.com/xuri/excelize/v2"
)

const maxBatchFileSize = 5 << 20
const maxBatchInputs = 1000

// stripComment removes a full-line or trailing "# comment". A trailing comment
// is only stripped when the # is preceded by whitespace, so SMILES triple
// bonds (C#N) survive.
func stripComment(line string) string {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "#") {
		return ""
	}
	if i := strings.Index(line, " #"); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	return line
}

// batchSummary and batchData are used by both BatchStartHandler (indirectly) and BatchStreamHandler.
type batchSummary struct {
	Total    int
	Found    int
	NotFound int
	Errors   int
}

type batchData struct {
	Results     []resolver.CompoundResult
	ResultsJSON string
	Summary     batchSummary
	Error       string
	SystemID    string
	HasRoles    bool
}

type BatchStartHandler struct {
	tmpl     *template.Template
	resolver resolver.Resolver
	store    *jobs.Store
}

func NewBatchStartHandler(tmpl *template.Template, r resolver.Resolver, store *jobs.Store) *BatchStartHandler {
	return &BatchStartHandler{tmpl: tmpl, resolver: r, store: store}
}

type startResponse struct {
	Job   string `json:"job,omitempty"`
	Total int    `json:"total,omitempty"`
	Error string `json:"error,omitempty"`
}

func (h *BatchStartHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBatchFileSize)

	var inputs []string
	var roleMap map[string]string

	if raw := strings.TrimSpace(r.FormValue("inputs")); raw != "" {
		scanner := bufio.NewScanner(strings.NewReader(raw))
		for scanner.Scan() {
			if line := stripComment(scanner.Text()); line != "" {
				inputs = append(inputs, line)
			}
		}
		if err := scanner.Err(); err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(startResponse{Error: "Failed to read inputs."})
			return
		}
	} else {
		file, header, err := r.FormFile("file")
		if err != nil {
			msg := "Please provide inputs via the text area or upload a file."
			if err.Error() == "http: request body too large" {
				msg = "File too large — maximum size is 5 MB."
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(startResponse{Error: msg})
			return
		}
		defer file.Close()

		if strings.HasSuffix(strings.ToLower(header.Filename), ".cdxml") {
			data, err := io.ReadAll(file)
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(startResponse{Error: "Could not read CDXML file."})
				return
			}
			parseCtx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			entries, err := parseCDXML(parseCtx, data)
			cancel()
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(startResponse{Error: "Could not parse CDXML file."})
				return
			}
			roleMap = make(map[string]string, len(entries))
			for _, e := range entries {
				inputs = append(inputs, e.Input)
				roleMap[e.Input] = e.Role
			}
		} else if strings.HasSuffix(strings.ToLower(header.Filename), ".xlsx") {
			f, err := excelize.OpenReader(file)
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(startResponse{Error: "Could not read Excel file."})
				return
			}
			defer f.Close()
			sheet := f.GetSheetName(0)
			rows, err := f.GetRows(sheet)
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(startResponse{Error: "Could not read Excel sheet."})
				return
			}
			for _, row := range rows {
				if len(row) > 0 {
					if t := stripComment(row[0]); t != "" {
						inputs = append(inputs, t)
					}
				}
			}
		} else {
			scanner := bufio.NewScanner(file)
			for scanner.Scan() {
				if line := stripComment(scanner.Text()); line != "" {
					inputs = append(inputs, line)
				}
			}
			if err := scanner.Err(); err != nil {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(startResponse{Error: "Failed to read uploaded file."})
				return
			}
		}
	}

	if len(inputs) == 0 {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(startResponse{Error: "No valid inputs found — enter one per line."})
		return
	}
	if len(inputs) > maxBatchInputs {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(startResponse{Error: fmt.Sprintf("Too many identifiers — maximum is %d per batch (got %d).", maxBatchInputs, len(inputs))})
		return
	}

	ip := realClientIP(r)
	opts := resolver.BatchOpts{
		Synonyms: r.FormValue("opt_synonyms") != "0",
		GHS:      r.FormValue("opt_ghs") == "1",
	}
	id, job := h.store.New(len(inputs))

	go func() {
		ctx := resolver.WithClientIP(job.Ctx, ip)
		ctx = resolver.WithBatchOpts(ctx, opts)
		results, err := h.resolver.BatchWithProgress(ctx, inputs, func(_, _ int) { job.Incr() })
		if err == nil {
			for i := range results {
				if roleMap != nil {
					results[i].Role = roleMap[results[i].Input]
				}
			}
		}
		job.Finish(results, err)
	}()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(startResponse{Job: id, Total: len(inputs)})
}
