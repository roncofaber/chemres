package handlers

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// BatchEntry is an input identifier with its reaction role.
type BatchEntry struct {
	Input string
	Role  string
}

type cdxmlStep struct {
	Reactants string `xml:"ReactionStepReactants,attr"`
	Products  string `xml:"ReactionStepProducts,attr"`
	Above     string `xml:"ReactionStepObjectsAboveArrow,attr"`
	Below     string `xml:"ReactionStepObjectsBelowArrow,attr"`
}

// maxCDXMLRefs bounds the objects a reaction scheme may reference.
const maxCDXMLRefs = 2 * maxBatchInputs

var errTooManyRefs = errors.New("cdxml: too many objects in reaction scheme")

// parseCDXML extracts batch entries (identifier + role) from raw CDXML bytes,
// in reaction order. A compound with several roles yields one entry per role.
func parseCDXML(ctx context.Context, data []byte) ([]BatchEntry, error) {
	smiles, err := cdxmlToSMILES(ctx, data)
	if err != nil {
		return nil, err
	}
	return cdxmlEntries(data, smiles)
}

// cdxmlToSMILES runs obabel on the CDXML data and returns fragmentID → SMILES.
func cdxmlToSMILES(ctx context.Context, data []byte) (map[string]string, error) {
	f, err := os.CreateTemp("", "chemres-*.cdxml")
	if err != nil {
		return nil, fmt.Errorf("cdxml temp file: %w", err)
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return nil, fmt.Errorf("cdxml write: %w", err)
	}
	f.Close()

	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(runCtx, "obabel", f.Name(), "-osmi").Output()
	if runCtx.Err() != nil {
		return nil, fmt.Errorf("obabel: %w", runCtx.Err())
	}
	// obabel exits non-zero when some molecules fail; partial output is still useful.
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return nil, fmt.Errorf("obabel: %w", err)
	}

	m := make(map[string]string)
	for line := range strings.SplitSeq(string(out), "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), "\t", 2)
		if len(parts) < 2 {
			continue
		}
		smiles := strings.TrimSpace(parts[0])
		id := strings.TrimSpace(parts[1])
		if smiles == "" || smiles == "*" || id == "" {
			continue
		}
		m[id] = smiles
	}
	return m, nil
}

// cdxmlEntries walks the reaction steps, turning drawn structures into SMILES
// and text above or below the arrow into chemical names.
func cdxmlEntries(data []byte, smiles map[string]string) ([]BatchEntry, error) {
	var doc struct {
		XMLName xml.Name    `xml:"CDXML"`
		Steps   []cdxmlStep `xml:"page>scheme>step"`
	}
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("cdxml: %w", err)
	}

	type stepRefs struct {
		ids      []string
		role     string
		withText bool
	}
	var refs []stepRefs
	wanted := map[string]bool{}
	total := 0
	for i, step := range doc.Steps {
		for _, sr := range []stepRefs{
			{strings.Fields(step.Reactants), "Reactant", false},
			{strings.Fields(step.Above), "Reagent", true},
			{strings.Fields(step.Below), "Condition", true},
			{strings.Fields(step.Products), "Product", false},
		} {
			sr.role = fmt.Sprintf("%s (R%d)", sr.role, i+1)
			total += len(sr.ids)
			for _, id := range sr.ids {
				wanted[id] = true
			}
			refs = append(refs, sr)
		}
	}
	if total > maxCDXMLRefs {
		return nil, errTooManyRefs
	}

	objects := indexCDXML(data, wanted)
	seen := map[BatchEntry]bool{}
	var entries []BatchEntry
	add := func(input, role string) {
		e := BatchEntry{Input: input, Role: role}
		if !seen[e] {
			seen[e] = true
			entries = append(entries, e)
		}
	}
	for _, sr := range refs {
		for _, id := range sr.ids {
			obj := objects[id]
			if obj == nil {
				continue
			}
			for _, fid := range obj.fragments {
				if s := smiles[fid]; s != "" {
					add(s, sr.role)
				}
			}
			// Text inside a drawn structure is atom labels, not a name.
			if sr.withText && len(obj.fragments) == 0 {
				for _, tok := range splitCondText(obj.text) {
					add(tok, sr.role)
				}
			}
		}
	}
	return entries, nil
}

// cdxmlObject is a page object referenced by a reaction step.
type cdxmlObject struct {
	fragments []string // its own ID for a fragment, the child fragments for a group
	text      string
}

// indexCDXML collects the wanted objects in a single pass over the document.
func indexCDXML(data []byte, wanted map[string]bool) map[string]*cdxmlObject {
	type frame struct {
		obj       *cdxmlObject
		group     bool
		textStart int
	}
	objects := make(map[string]*cdxmlObject, len(wanted))
	var stack []frame
	var text []string

	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			return objects
		}
		switch t := tok.(type) {
		case xml.StartElement:
			id := ""
			for _, a := range t.Attr {
				if a.Name.Local == "id" {
					id = a.Value
				}
			}
			isFragment := t.Name.Local == "fragment"
			if isFragment && len(stack) > 0 {
				if parent := stack[len(stack)-1]; parent.group && parent.obj != nil {
					parent.obj.fragments = append(parent.obj.fragments, id)
				}
			}
			fr := frame{group: t.Name.Local == "group", textStart: len(text)}
			if wanted[id] && objects[id] == nil {
				fr.obj = &cdxmlObject{}
				if isFragment {
					fr.obj.fragments = []string{id}
				}
				objects[id] = fr.obj
			}
			stack = append(stack, fr)
		case xml.EndElement:
			fr := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if fr.obj != nil {
				fr.obj.text = joinText(text[fr.textStart:])
			}
		case xml.CharData:
			if s := strings.TrimSpace(string(t)); s != "" {
				text = append(text, s)
			}
		}
	}
}

// joinText joins text runs with spaces, up to maxInputLength bytes.
func joinText(parts []string) string {
	var b strings.Builder
	for _, p := range parts {
		if b.Len()+len(p) > maxInputLength {
			break
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(p)
	}
	return b.String()
}

var (
	// Parentheses inside a name, as in Pd(OAc)2, are part of it; those set off
	// by a space or holding an amount are notes.
	parenRE = regexp.MustCompile(`\s+\([^)]*\)|\(\s*[\d.]+\s*(?:equiv|eq|mol|mmol|mL|mg|g|M|%)\b?[^)]*\)`)
	// Commas in locants (1,4- or N,N-) do not separate chemicals.
	locantRE    = regexp.MustCompile(`\b(?:\d+[a-z]?|[NOSP])'*(?:,(?:\d+[a-z]?|[NOSP])'*)+-`)
	condSplitRE = regexp.MustCompile(`[,;\n]+`)
	amountRE    = regexp.MustCompile(`(?i)^\d+(?:\.\d+)?\s*(?:equiv\.?|eq\.?|mol\s*%|wt\s*%|%|mmol|mol|mL|µL|mg|g)(?:\s+|$)`)
	condSkipRE  = regexp.MustCompile(`(?i)°|^[\d.\s%-]+$|\d\s*(?:h|min|M)\b` +
		`|^\d+(?:\.\d+)?(?:\s*[-–]\s*\d+(?:\.\d+)?)?\s*(?:hrs?|hours?|mins?|minutes?|s|sec|d|days?|N|mM|atm|bar|psi|K|W|nm|C)\b` +
		`|^rt$|^reflux$|^overnight$`)
)

// splitCondText splits a condition string into resolvable chemical name tokens,
// stripping temperature, time, amount and parenthetical qualifiers.
func splitCondText(text string) []string {
	const comma = "\x00"
	text = parenRE.ReplaceAllString(text, "")
	text = locantRE.ReplaceAllStringFunc(text, func(s string) string {
		return strings.ReplaceAll(s, ",", comma)
	})
	var result []string
	for _, tok := range condSplitRE.Split(text, -1) {
		tok = strings.TrimSpace(strings.ReplaceAll(tok, comma, ","))
		tok = strings.TrimSpace(amountRE.ReplaceAllString(tok, ""))
		if len([]rune(tok)) < 2 || condSkipRE.MatchString(tok) {
			continue
		}
		result = append(result, tok)
	}
	return result
}
