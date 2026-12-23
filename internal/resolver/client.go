package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

const pubchemBase = "https://pubchem.ncbi.nlm.nih.gov/rest/pug"
const pubchemViewBase = "https://pubchem.ncbi.nlm.nih.gov/rest/pug_view"
const pubchemAutocomplete = "https://pubchem.ncbi.nlm.nih.gov/rest/autocomplete"
const propertyFields = "IUPACName,MolecularFormula,MolecularWeight,InChIKey,CanonicalSMILES,IsomericSMILES,SMILES,ConnectivitySMILES,Title," +
	"InChI,XLogP,ExactMass,TPSA,HBondDonorCount,HBondAcceptorCount,RotatableBondCount,AtomStereoCount,Charge,Volume3D"

const (
	rateLimitPerSec = 4
	rateBurst       = 4
	// PubChem's usage policy allows 5 requests/s per source address, which all
	// of this server's users share.
	globalRatePerSec = 5
	maxRetries       = 3
)

var retryBackoffs = []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, 1000 * time.Millisecond}

var ErrNotFound = errors.New("not found")
var errBadInput = errors.New("bad input")
var casRE = regexp.MustCompile(`^\d{2,7}-\d{2}-\d$`)

// registryNumberRE also matches EC numbers (NNN-NNN-N) and similar codes.
var registryNumberRE = regexp.MustCompile(`^\d+-\d+-\d+$`)
var inchiKeyRE = regexp.MustCompile(`^[A-Z]{14}-[A-Z]{10}-[A-Z]$`)

// isValidCAS reports whether s has correct CAS Registry Number shape AND check digit.
// Format: NNNNNNN-NN-N (2-7 digits, 2 digits, 1 check digit), e.g. 64-17-5 (ethanol).
// The check digit is the last digit of the sum of all preceding digits, each
// multiplied by its distance (1-indexed) from the check digit, mod 10.
func isValidCAS(s string) bool {
	if !casRE.MatchString(s) {
		return false
	}
	digits := strings.ReplaceAll(s, "-", "")
	sum, weight := 0, 1
	for i := len(digits) - 2; i >= 0; i-- {
		sum += int(digits[i]-'0') * weight
		weight++
	}
	check := int(digits[len(digits)-1] - '0')
	return sum%10 == check
}

func firstCAS(synonyms []string) string {
	for _, s := range synonyms {
		if isValidCAS(s) {
			return s
		}
	}
	return ""
}

func firstCommonName(synonyms []string) string {
	for _, s := range synonyms {
		if registryNumberRE.MatchString(s) || inchiKeyRE.MatchString(s) {
			continue
		}
		if strings.ContainsRune(s, ':') {
			continue
		}
		return s
	}
	return ""
}

var globalLimiter = rate.NewLimiter(globalRatePerSec, globalRatePerSec)

// limiterIdleTTL is how long a per-IP rate limiter survives without traffic
// before the sweep goroutine drops it.
const limiterIdleTTL = 10 * time.Minute

type limiterEntry struct {
	lim      *rate.Limiter
	lastSeen atomic.Int64
}

type pubchemClient struct {
	baseURL          string
	viewBase         string
	autocompleteBase string
	http             *http.Client
	global           *rate.Limiter
	limiters         sync.Map
}

func newPubchemClient() *pubchemClient {
	c := &pubchemClient{
		baseURL:          pubchemBase,
		viewBase:         pubchemViewBase,
		autocompleteBase: pubchemAutocomplete,
		http:             &http.Client{Timeout: 15 * time.Second},
		global:           globalLimiter,
	}
	go func() {
		ticker := time.NewTicker(time.Minute)
		for range ticker.C {
			c.sweepLimiters()
		}
	}()
	return c
}

func (c *pubchemClient) limiterFor(ip string) *rate.Limiter {
	if ip == "" {
		return nil
	}
	v, _ := c.limiters.LoadOrStore(ip, &limiterEntry{lim: rate.NewLimiter(rateLimitPerSec, rateBurst)})
	e := v.(*limiterEntry)
	e.lastSeen.Store(time.Now().UnixNano())
	return e.lim
}

func (c *pubchemClient) sweepLimiters() {
	cutoff := time.Now().Add(-limiterIdleTTL).UnixNano()
	c.limiters.Range(func(k, v any) bool {
		if v.(*limiterEntry).lastSeen.Load() < cutoff {
			c.limiters.Delete(k)
		}
		return true
	})
}

func isTransient(statusCode int, err error) bool {
	if err != nil {
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return true
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return true
		}
		return false
	}
	if statusCode >= 400 && statusCode < 500 {
		return false
	}
	return statusCode >= 500
}

func (c *pubchemClient) do(ctx context.Context, req *http.Request) (*http.Response, error) {
	if ip := clientIPFromCtx(ctx); ip != "" {
		req.Header.Set("X-Forwarded-For", ip)
	}

	lim := c.limiterFor(clientIPFromCtx(ctx))
	if lim != nil {
		if err := lim.Wait(ctx); err != nil {
			return nil, err
		}
	}

	var (
		resp *http.Response
		err  error
	)
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			log.Printf("WARN pubchem retry attempt=%d ip=%s", attempt, clientIPFromCtx(ctx))
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(retryBackoffs[attempt-1]):
			}
		}
		if c.global != nil {
			if err := c.global.Wait(ctx); err != nil {
				return nil, err
			}
		}
		resp, err = c.http.Do(req.Clone(ctx))
		if err != nil {
			if isTransient(0, err) {
				continue
			}
			return nil, err
		}
		if isTransient(resp.StatusCode, nil) {
			resp.Body.Close()
			resp = nil
			continue
		}
		return resp, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("pubchem unavailable after %d retries", maxRetries)
}

type propertyRow struct {
	CID                int      `json:"CID"`
	IUPACName          string   `json:"IUPACName"`
	MolecularFormula   string   `json:"MolecularFormula"`
	MolecularWeight    string   `json:"MolecularWeight"`
	InChIKey           string   `json:"InChIKey"`
	CanonicalSMILES    string   `json:"CanonicalSMILES"`
	IsomericSMILES     string   `json:"IsomericSMILES"`
	SMILES             string   `json:"SMILES"`
	ConnectivitySMILES string   `json:"ConnectivitySMILES"`
	Title              string   `json:"Title"`
	InChI              string   `json:"InChI"`
	XLogP              *float64 `json:"XLogP"`
	ExactMass          string   `json:"ExactMass"`
	TPSA               *float64 `json:"TPSA"`
	HBondDonorCount    *int     `json:"HBondDonorCount"`
	HBondAcceptorCount *int     `json:"HBondAcceptorCount"`
	RotatableBondCount *int     `json:"RotatableBondCount"`
	AtomStereoCount    *int     `json:"AtomStereoCount"`
	Charge             *int     `json:"Charge"`
	Volume3D           *float64 `json:"Volume3D"`
}

type propertyTable struct {
	Properties []propertyRow `json:"Properties"`
}

type propertyResponse struct {
	PropertyTable propertyTable `json:"PropertyTable"`
}

type synonymEntry struct {
	CID     int      `json:"CID"`
	Synonym []string `json:"Synonym"`
}

type synonymInfo struct {
	Information []synonymEntry `json:"Information"`
}

type synonymResponse struct {
	InformationList synonymInfo `json:"InformationList"`
}

// fetchProperties fetches compound properties. When postKey is non-empty, the
// identifier is sent as a POST body (required for SMILES and InChI); otherwise
// the identifier is embedded in the URL path as a GET request.
func (c *pubchemClient) fetchProperties(ctx context.Context, namespace, identifier, postKey string) (propertyResponse, error) {
	path := fmt.Sprintf("%s/compound/%s/property/%s/JSON", c.baseURL, namespace, propertyFields)

	var req *http.Request
	var err error
	if postKey != "" {
		body := strings.NewReader(url.Values{postKey: {identifier}}.Encode())
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, path, body)
		if err != nil {
			return propertyResponse{}, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		getURL := fmt.Sprintf("%s/compound/%s/%s/property/%s/JSON",
			c.baseURL, namespace, url.PathEscape(identifier), propertyFields)
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, getURL, nil)
		if err != nil {
			return propertyResponse{}, err
		}
	}

	resp, err := c.do(ctx, req)
	if err != nil {
		return propertyResponse{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return propertyResponse{}, ErrNotFound
	}
	if resp.StatusCode == http.StatusBadRequest {
		return propertyResponse{}, errBadInput
	}
	if resp.StatusCode != http.StatusOK {
		return propertyResponse{}, fmt.Errorf("pubchem returned %d", resp.StatusCode)
	}
	var result propertyResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return propertyResponse{}, fmt.Errorf("decoding property response: %w", err)
	}
	return result, nil
}

// mapProperties copies a PubChem property row into a result, falling back to
// the current field names when the deprecated ones are absent. PubChem's SMILES
// carries stereochemistry and isotopes; ConnectivitySMILES does not.
func mapProperties(result *CompoundResult, p propertyRow) {
	result.CID = p.CID
	result.IUPAC = p.IUPACName
	result.Canonical = p.CanonicalSMILES
	if result.Canonical == "" {
		result.Canonical = p.ConnectivitySMILES
	}
	result.Isomeric = p.IsomericSMILES
	if result.Isomeric == "" {
		result.Isomeric = p.SMILES
	}
	result.Formula = p.MolecularFormula
	result.MW = p.MolecularWeight
	result.InChIKey = p.InChIKey
	result.InChI = p.InChI
	result.CommonName = p.Title
	result.XLogP = p.XLogP
	result.ExactMass = p.ExactMass
	result.TPSA = p.TPSA
	result.HBondDonorCount = p.HBondDonorCount
	result.HBondAcceptorCount = p.HBondAcceptorCount
	result.RotatableBondCount = p.RotatableBondCount
	result.AtomStereoCount = p.AtomStereoCount
	result.Charge = p.Charge
	result.Volume3D = p.Volume3D
}

func (c *pubchemClient) fetchSynonyms(ctx context.Context, cid int) (cas string, synonyms []string, err error) {
	u := fmt.Sprintf("%s/compound/cid/%d/synonyms/JSON", c.baseURL, cid)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", nil, err
	}
	resp, err := c.do(ctx, req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("synonyms fetch returned %d", resp.StatusCode)
	}
	var sr synonymResponse
	if err := json.NewDecoder(resp.Body).Decode(&sr); err != nil {
		return "", nil, err
	}
	if len(sr.InformationList.Information) == 0 {
		return "", nil, nil
	}
	synonyms = sr.InformationList.Information[0].Synonym
	return firstCAS(synonyms), synonyms, nil
}

type synonymBatchEntry struct {
	CAS      string
	Synonyms []string
}

// synonymsChunkSize keeps each request's CID list well under URL length limits.
const synonymsChunkSize = 100

// fetchSynonymsBatch fetches synonyms for a list of CIDs, chunked so the
// request URL stays within the limits PubChem accepts.
func (c *pubchemClient) fetchSynonymsBatch(ctx context.Context, cids []int) (map[int]synonymBatchEntry, error) {
	if len(cids) == 0 {
		return nil, nil
	}
	out := make(map[int]synonymBatchEntry, len(cids))
	for start := 0; start < len(cids); start += synonymsChunkSize {
		end := min(start+synonymsChunkSize, len(cids))
		m, err := c.fetchSynonymsChunk(ctx, cids[start:end])
		if err != nil {
			return nil, err
		}
		maps.Copy(out, m)
	}
	return out, nil
}

func (c *pubchemClient) fetchSynonymsChunk(ctx context.Context, cids []int) (map[int]synonymBatchEntry, error) {
	if len(cids) == 0 {
		return nil, nil
	}
	cidStrs := make([]string, len(cids))
	for i, cid := range cids {
		cidStrs[i] = strconv.Itoa(cid)
	}
	u := fmt.Sprintf("%s/compound/cid/%s/synonyms/JSON",
		c.baseURL, strings.Join(cidStrs, ","))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("batch synonyms fetch returned %d", resp.StatusCode)
	}
	var sr synonymResponse
	if err := json.NewDecoder(resp.Body).Decode(&sr); err != nil {
		return nil, err
	}
	m := make(map[int]synonymBatchEntry, len(sr.InformationList.Information))
	for _, entry := range sr.InformationList.Information {
		m[entry.CID] = synonymBatchEntry{CAS: firstCAS(entry.Synonym), Synonyms: entry.Synonym}
	}
	return m, nil
}

// ── GHS ──────────────────────────────────────────────────────────────────────

type ghsMarkup struct {
	Type  string `json:"Type"`
	URL   string `json:"URL"`
	Extra string `json:"Extra"`
}

type ghsStringWithMarkup struct {
	String string      `json:"String"`
	Markup []ghsMarkup `json:"Markup"`
}

type ghsValue struct {
	StringWithMarkup []ghsStringWithMarkup `json:"StringWithMarkup"`
}

type ghsInfoEntry struct {
	ReferenceNumber int      `json:"ReferenceNumber"`
	Name            string   `json:"Name"`
	Value           ghsValue `json:"Value"`
}

type ghsSectionInner struct {
	TOCHeading  string         `json:"TOCHeading"`
	Information []ghsInfoEntry `json:"Information"`
}

type ghsSectionMid struct {
	TOCHeading string            `json:"TOCHeading"`
	Section    []ghsSectionInner `json:"Section"`
}

type ghsSectionOuter struct {
	TOCHeading string          `json:"TOCHeading"`
	Section    []ghsSectionMid `json:"Section"`
}

type ghsRecord struct {
	Section []ghsSectionOuter `json:"Section"`
}

type ghsResponse struct {
	Record ghsRecord `json:"Record"`
}

// fetchGHS returns GHS classification for the given CID, or nil if none / not classified.
func (c *pubchemClient) fetchGHS(ctx context.Context, cid int) (*GHSData, error) {
	u := fmt.Sprintf("%s/data/compound/%d/JSON?heading=GHS+Classification", c.viewBase, cid)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("pug_view ghs returned %d", resp.StatusCode)
	}

	var gr ghsResponse
	if err := json.NewDecoder(resp.Body).Decode(&gr); err != nil {
		return nil, err
	}

	// Navigate: Record.Section[Safety].Section[Hazards].Section[GHS Classification]
	var infos []ghsInfoEntry
	for _, outer := range gr.Record.Section {
		for _, mid := range outer.Section {
			for _, inner := range mid.Section {
				if inner.TOCHeading == "GHS Classification" {
					infos = inner.Information
				}
			}
		}
	}
	if len(infos) == 0 {
		return nil, nil
	}

	// Group by ReferenceNumber; prefer the ECHA aggregated entry (has > 1 field including
	// "ECHA C&L Notifications Summary"), fall back to first group.
	type group struct {
		ref     int
		entries []ghsInfoEntry
	}
	order := []int{}
	byRef := map[int][]ghsInfoEntry{}
	for _, info := range infos {
		if _, seen := byRef[info.ReferenceNumber]; !seen {
			order = append(order, info.ReferenceNumber)
		}
		byRef[info.ReferenceNumber] = append(byRef[info.ReferenceNumber], info)
	}

	chosen := order[0]
	foundECHA := false
	for _, ref := range order {
		for _, e := range byRef[ref] {
			if e.Name == "ECHA C&L Notifications Summary" {
				chosen = ref
				foundECHA = true
				break
			}
		}
		if foundECHA {
			break
		}
	}

	entries := byRef[chosen]

	ghs := &GHSData{}
	for _, e := range entries {
		switch e.Name {
		case "Signal":
			if len(e.Value.StringWithMarkup) > 0 {
				ghs.Signal = strings.TrimSpace(e.Value.StringWithMarkup[0].String)
			}
		case "Pictogram(s)":
			seen := map[string]bool{}
			for _, swm := range e.Value.StringWithMarkup {
				for _, m := range swm.Markup {
					if m.Type == "Icon" && m.URL != "" {
						// Extract "GHS02" from URL ending in "/GHS02.svg"
						parts := strings.Split(m.URL, "/")
						name := strings.TrimSuffix(parts[len(parts)-1], ".svg")
						if name != "" && !seen[name] {
							seen[name] = true
							ghs.Pictograms = append(ghs.Pictograms, name)
						}
					}
				}
			}
		case "GHS Hazard Statements":
			for _, swm := range e.Value.StringWithMarkup {
				s := strings.TrimSpace(swm.String)
				if len(s) > 1 && s[0] == 'H' && s[1] >= '0' && s[1] <= '9' {
					ghs.HStatements = append(ghs.HStatements, s)
				}
			}
		case "Precautionary Statement Codes":
			if len(e.Value.StringWithMarkup) > 0 {
				ghs.PCodes = strings.TrimSpace(e.Value.StringWithMarkup[0].String)
			}
		}
	}

	if len(ghs.HStatements) == 0 {
		return nil, nil // not classified or no data
	}
	return ghs, nil
}

// addSynonymsAndGHS fills in CAS, synonyms and hazard data for a resolved
// compound. Failures are logged and leave the fields empty.
func (c *pubchemClient) addSynonymsAndGHS(ctx context.Context, result *CompoundResult) {
	var (
		wg     sync.WaitGroup
		cas    string
		syns   []string
		synErr error
		ghs    *GHSData
		ghsErr error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		cas, syns, synErr = c.fetchSynonyms(ctx, result.CID)
	}()
	go func() {
		defer wg.Done()
		ghs, ghsErr = c.fetchGHS(ctx, result.CID)
	}()
	wg.Wait()

	if synErr != nil {
		log.Printf("WARN fetchSynonyms cid=%d: %v", result.CID, synErr)
	} else {
		result.CAS = cas
		result.Synonyms = syns
		if result.CommonName == "" {
			result.CommonName = firstCommonName(syns)
		}
	}
	if ghsErr != nil {
		log.Printf("WARN fetchGHS cid=%d: %v", result.CID, ghsErr)
	} else {
		result.GHS = ghs
	}
}

type autocompleteResponse struct {
	DictionaryTerms struct {
		Compound []string `json:"compound"`
	} `json:"dictionary_terms"`
}

func (c *pubchemClient) autocomplete(ctx context.Context, prefix string, limit int) ([]string, error) {
	u := fmt.Sprintf("%s/compound/%s/JSON?limit=%d", c.autocompleteBase, url.PathEscape(prefix), limit)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil
	}
	var result autocompleteResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return result.DictionaryTerms.Compound, nil
}
