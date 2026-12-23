package handlers

import (
	"bufio"
	"context"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/roncofaber/chemres/internal/jobs"
	"github.com/roncofaber/chemres/internal/resolver"
	"github.com/xuri/excelize/v2"
)

const maxBatchFileSize = 5 << 20
const maxBatchInputs = 1000

// maxExcelUnzipped bounds how far an .xlsx upload may expand; the production
// machine has 256 MB of memory.
const maxExcelUnzipped = 32 << 20

// excelInputs reads identifiers from the first column of the first sheet,
// stopping once the batch limit is exceeded.
func excelInputs(f *excelize.File) ([]string, error) {
	rows, err := f.Rows(f.GetSheetName(0))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var inputs []string
	for rows.Next() && len(inputs) <= maxBatchInputs {
		row, err := rows.Columns()
		if err != nil {
			return nil, err
		}
		if len(row) > 0 {
			if t := stripComment(row[0]); t != "" {
				inputs = append(inputs, t)
			}
		}
	}
	return inputs, rows.Error()
}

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
	var roles []string // parallel to inputs; empty when roles are unknown

	if raw := strings.TrimSpace(r.FormValue("inputs")); raw != "" {
		scanner := bufio.NewScanner(strings.NewReader(raw))
		for scanner.Scan() {
			if line := stripComment(scanner.Text()); line != "" {
				inputs = append(inputs, line)
			}
		}
		if err := scanner.Err(); err != nil {
			writeJSON(w, http.StatusOK, startResponse{Error: "Failed to read inputs."})
			return
		}
	} else {
		file, header, err := r.FormFile("file")
		if err != nil {
			msg := "Please provide inputs via the text area or upload a file."
			if err.Error() == "http: request body too large" {
				msg = "File too large — maximum size is 5 MB."
			}
			writeJSON(w, http.StatusOK, startResponse{Error: msg})
			return
		}
		defer file.Close()

		if strings.HasSuffix(strings.ToLower(header.Filename), ".cdxml") {
			data, err := io.ReadAll(file)
			if err != nil {
				writeJSON(w, http.StatusOK, startResponse{Error: "Could not read CDXML file."})
				return
			}
			parseCtx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			entries, err := parseCDXML(parseCtx, data)
			cancel()
			if err != nil {
				writeJSON(w, http.StatusOK, startResponse{Error: "Could not parse CDXML file."})
				return
			}
			for _, e := range entries {
				inputs = append(inputs, e.Input)
				roles = append(roles, e.Role)
			}
		} else if strings.HasSuffix(strings.ToLower(header.Filename), ".xlsx") {
			f, err := excelize.OpenReader(file, excelize.Options{UnzipSizeLimit: maxExcelUnzipped})
			if err != nil {
				writeJSON(w, http.StatusOK, startResponse{Error: "Could not read Excel file."})
				return
			}
			defer f.Close()
			inputs, err = excelInputs(f)
			if err != nil {
				writeJSON(w, http.StatusOK, startResponse{Error: "Could not read Excel sheet."})
				return
			}
		} else {
			scanner := bufio.NewScanner(file)
			for scanner.Scan() {
				if line := stripComment(scanner.Text()); line != "" {
					inputs = append(inputs, line)
				}
			}
			if err := scanner.Err(); err != nil {
				writeJSON(w, http.StatusOK, startResponse{Error: "Failed to read uploaded file."})
				return
			}
		}
	}

	if len(inputs) == 0 {
		writeJSON(w, http.StatusOK, startResponse{Error: "No valid inputs found — enter one per line."})
		return
	}
	if len(inputs) > maxBatchInputs {
		writeJSON(w, http.StatusOK, startResponse{Error: fmt.Sprintf("Too many identifiers — maximum is %d per batch.", maxBatchInputs)})
		return
	}

	for _, in := range inputs {
		if len(in) > maxInputLength {
			writeJSON(w, http.StatusOK, startResponse{Error: fmt.Sprintf("One or more identifiers exceed the maximum length of %d characters.", maxInputLength)})
			return
		}
	}
	if role := r.FormValue("role"); role != "" && roles == nil {
		roles = slices.Repeat([]string{role}, len(inputs))
	}

	ip := realClientIP(r)
	opts := resolver.BatchOpts{
		Synonyms: r.FormValue("opt_synonyms") != "0",
		GHS:      r.FormValue("opt_ghs") == "1",
	}
	id, job, err := h.store.New(ip, len(inputs))
	if err != nil {
		writeJSON(w, http.StatusOK, startResponse{Error: "Too many batches are running — wait for one to finish and try again."})
		return
	}
	opts.OnGHS = job.SetGHS

	go func() {
		ctx := resolver.WithClientIP(job.Ctx, ip)
		ctx = resolver.WithBatchOpts(ctx, opts)
		results, err := h.resolver.BatchWithProgress(ctx, inputs, func(_, _ int) { job.Incr() })
		if err == nil {
			for i := range roles {
				results[i].Role = roles[i]
			}
		}
		job.Finish(results, err)
	}()

	writeJSON(w, http.StatusOK, startResponse{Job: id, Total: len(inputs)})
}
