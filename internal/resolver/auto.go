package resolver

import (
	"context"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// looksLikeSMILES returns true when the input is confidently a SMILES string.
// Requires explicit SMILES notation chars OR a pure SMILES-alphabet sequence
// of length > 2 containing at least one organic element.
func looksLikeSMILES(s string) bool {
	if strings.ContainsAny(s, " \t") {
		return false // SMILES never contain spaces
	}
	if strings.ContainsAny(s, "()=[#@/\\") {
		return true // unambiguous SMILES notation
	}
	if len([]rune(s)) <= 2 {
		return false
	}
	for _, c := range s {
		switch c {
		case 'B', 'C', 'N', 'O', 'P', 'S', 'F', 'I', 'H',
			'b', 'c', 'n', 'o', 'p', 's',
			'r', 'l', // Br, Cl
			'0', '1', '2', '3', '4', '5', '6', '7', '8', '9',
			'.', '+', '-', ':', '%', '[', ']':
		default:
			return false // char not in SMILES alphabet
		}
	}
	return strings.ContainsAny(s, "CNOSPFIbcnosp")
}

// hasNonSmilesChar returns true when the input contains at least one character
// that cannot appear in a SMILES string — a strong signal it is a name.
func hasNonSmilesChar(s string) bool {
	for _, c := range s {
		switch c {
		case 'B', 'C', 'N', 'O', 'P', 'S', 'F', 'I', 'H',
			'b', 'c', 'n', 'o', 'p', 's',
			'r', 'l',
			'0', '1', '2', '3', '4', '5', '6', '7', '8', '9',
			'(', ')', '[', ']', '=', '#', '@', '/', '\\',
			'.', '+', '-', ':', '%', ' ':
		default:
			return true
		}
	}
	return false
}

// AutoResolver routes to the appropriate sub-resolver using a three-tier strategy:
//  1. Confident SMILES  → direct SMILES route
//  2. Confident name    → direct name route
//  3. Ambiguous         → try SMILES first, fall back to name on 400
type AutoResolver struct {
	smiles *SmilesResolver
	name   *NameResolver
}

func NewAutoResolver() Resolver {
	client := newPubchemClient()
	return &AutoResolver{
		smiles: &SmilesResolver{client: client},
		name:   &NameResolver{client: client},
	}
}

func (r *AutoResolver) SystemID() string { return "auto" }

func (r *AutoResolver) resolve(ctx context.Context, input string, withSynonyms bool) (CompoundResult, error) {
	if casRE.MatchString(input) {
		if !isValidCAS(input) {
			return CompoundResult{
				Input:      input,
				Error:      "Not a valid CAS number — check digit doesn't match. Verify the number and try again.",
				Status:     StatusError,
				ResolvedAt: time.Now().UTC(),
			}, nil
		}
		return r.name.resolve(ctx, input, withSynonyms)
	}
	if inchiKeyRE.MatchString(input) || registryNumberRE.MatchString(input) {
		return r.name.resolve(ctx, input, withSynonyms)
	}
	if strings.HasPrefix(input, "InChI=") {
		return r.name.resolve(ctx, input, withSynonyms)
	}
	if looksLikeSMILES(input) {
		result, err := r.smiles.resolve(ctx, input, withSynonyms)
		if err == errBadInput {
			return r.name.resolve(ctx, input, withSynonyms)
		}
		return result, err
	}
	if hasNonSmilesChar(input) {
		return r.name.resolve(ctx, input, withSynonyms)
	}
	result, err := r.smiles.resolve(ctx, input, withSynonyms)
	if err == errBadInput {
		return r.name.resolve(ctx, input, withSynonyms)
	}
	return result, err
}

func (r *AutoResolver) Resolve(ctx context.Context, input string) (CompoundResult, error) {
	return r.resolve(ctx, input, true)
}

func (r *AutoResolver) BatchWithProgress(ctx context.Context, inputs []string, onResolve func(done, total int)) ([]CompoundResult, error) {
	opts := batchOptsFrom(ctx)

	results := make([]CompoundResult, len(inputs))
	sem := make(chan struct{}, batchWorkers)
	var wg sync.WaitGroup
	var doneCount atomic.Int32

	// Dedup: identical input strings resolve once and share the result —
	// avoids wasting rate-limited PubChem calls on repeated identifiers.
	type cacheEntry struct {
		once   sync.Once
		result CompoundResult
		err    error
	}
	var cacheMu sync.Mutex
	cache := make(map[string]*cacheEntry)
	getEntry := func(input string) *cacheEntry {
		cacheMu.Lock()
		defer cacheMu.Unlock()
		e, ok := cache[input]
		if !ok {
			e = &cacheEntry{}
			cache[input] = e
		}
		return e
	}

	for i, input := range inputs {
		wg.Add(1)
		go func(idx int, in string) {
			defer wg.Done()
			entry := getEntry(in)
			entry.once.Do(func() {
				sem <- struct{}{}
				defer func() { <-sem }()
				entry.result, entry.err = r.resolve(ctx, in, false)
			})
			res, err := entry.result, entry.err
			if err != nil {
				res = CompoundResult{Input: in, Status: StatusError, Error: "API error: " + err.Error(), ResolvedAt: time.Now().UTC()}
			}
			results[idx] = res
			n := int(doneCount.Add(1))
			onResolve(n, len(inputs))
		}(i, input)
	}
	wg.Wait()

	var cids []int
	cidIdx := make(map[int][]int)
	for i, res := range results {
		if res.CID != 0 {
			if _, seen := cidIdx[res.CID]; !seen {
				cids = append(cids, res.CID)
			}
			cidIdx[res.CID] = append(cidIdx[res.CID], i)
		}
	}

	if len(cids) == 0 {
		return results, nil
	}

	type synRes struct {
		m   map[int]synonymBatchEntry
		err error
	}
	type ghsRes struct {
		m   map[int]*GHSData
		err error
	}

	synCh := make(chan synRes, 1)
	ghsCh := make(chan ghsRes, 1)

	go func() {
		if !opts.Synonyms {
			synCh <- synRes{}
			return
		}
		m, err := r.name.client.fetchSynonymsBatch(ctx, cids)
		synCh <- synRes{m, err}
	}()

	go func() {
		if !opts.GHS {
			ghsCh <- ghsRes{}
			return
		}
		ghsMap := make(map[int]*GHSData, len(cids))
		var mu sync.Mutex
		ghsDone := 0
		progress := func() {
			if opts.OnGHS == nil {
				return
			}
			mu.Lock()
			ghsDone++
			n := ghsDone
			mu.Unlock()
			opts.OnGHS(n, len(cids))
		}
		var wg2 sync.WaitGroup
		sem2 := make(chan struct{}, batchWorkers)
		for _, cid := range cids {
			wg2.Add(1)
			go func(c int) {
				defer wg2.Done()
				sem2 <- struct{}{}
				defer func() { <-sem2 }()
				defer progress()
				ghs, err := r.name.client.fetchGHS(ctx, c)
				if err != nil {
					log.Printf("WARN fetchGHS cid=%d: %v", c, err)
					return
				}
				mu.Lock()
				ghsMap[c] = ghs
				mu.Unlock()
			}(cid)
		}
		wg2.Wait()
		ghsCh <- ghsRes{ghsMap, nil}
	}()

	sr := <-synCh
	gr := <-ghsCh

	if sr.err != nil {
		log.Printf("WARN fetchSynonymsBatch: %v", sr.err)
	}
	if len(sr.m) > 0 {
		for cid, idxs := range cidIdx {
			entry, ok := sr.m[cid]
			if !ok {
				continue
			}
			for _, i := range idxs {
				results[i].CAS = entry.CAS
				results[i].Synonyms = entry.Synonyms
				if results[i].CommonName == "" {
					results[i].CommonName = firstCommonName(entry.Synonyms)
				}
			}
		}
	}

	if len(gr.m) > 0 {
		for cid, idxs := range cidIdx {
			ghs := gr.m[cid]
			for _, i := range idxs {
				results[i].GHS = ghs
			}
		}
	}

	return results, nil
}

func (r *AutoResolver) Batch(ctx context.Context, inputs []string) ([]CompoundResult, error) {
	return r.BatchWithProgress(ctx, inputs, func(_, _ int) {})
}

func (r *AutoResolver) Suggest(ctx context.Context, query string) ([]string, error) {
	// Suppress autocomplete for SMILES and exact identifiers
	if looksLikeSMILES(query) || registryNumberRE.MatchString(query) || inchiKeyRE.MatchString(query) {
		return nil, nil
	}
	return r.name.Suggest(ctx, query)
}
