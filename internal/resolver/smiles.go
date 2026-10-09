package resolver

import (
	"context"
	"log"
	"sync"
	"time"
)

const batchWorkers = 5

type SmilesResolver struct {
	client *pubchemClient
}

func NewSmilesResolver() Resolver {
	return &SmilesResolver{client: newPubchemClient()}
}

func (r *SmilesResolver) SystemID() string { return "smiles" }

func (r *SmilesResolver) Resolve(ctx context.Context, input string) (CompoundResult, error) {
	return r.resolve(ctx, input, true)
}

func (r *SmilesResolver) resolve(ctx context.Context, input string, withSynonyms bool) (CompoundResult, error) {
	result := CompoundResult{Input: input, ResolvedAt: time.Now().UTC()}

	props, err := r.client.fetchProperties(ctx, "smiles", input, "smiles")
	if err == ErrNotFound {
		result.Error = "Not found in PubChem"
		result.Status = StatusNotFound
		return result, nil
	}
	if err == errBadInput {
		result.Error = "Invalid SMILES — not recognized by PubChem"
		result.Status = StatusError
		return result, errBadInput
	}
	if err != nil {
		return result, err
	}
	if len(props.PropertyTable.Properties) == 0 {
		result.Error = "Not found in PubChem"
		result.Status = StatusNotFound
		return result, nil
	}

	p := props.PropertyTable.Properties[0]
	if p.CID == 0 {
		result.Error = "Not found in PubChem"
		result.Status = StatusNotFound
		return result, nil
	}
	mapProperties(&result, p)

	if withSynonyms {
		if cas, syns, err := r.client.fetchSynonyms(ctx, p.CID); err != nil {
			log.Printf("WARN fetchSynonyms cid=%d: %v", p.CID, err)
		} else if cas != "" || len(syns) > 0 {
			result.CAS = cas
			result.Synonyms = syns
			if result.CommonName == "" {
				result.CommonName = firstCommonName(syns)
			}
		}
	}
	return result, nil
}

func (r *SmilesResolver) Suggest(_ context.Context, _ string) ([]string, error) { return nil, nil }

// batchResolve resolves each input concurrently, capped at batchWorkers.
// Shared by the single-system resolvers.
func batchResolve(ctx context.Context, inputs []string, resolve func(context.Context, string, bool) (CompoundResult, error)) []CompoundResult {
	results := make([]CompoundResult, len(inputs))
	sem := make(chan struct{}, batchWorkers)
	var wg sync.WaitGroup

	for i, input := range inputs {
		wg.Add(1)
		go func(idx int, in string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			res, err := resolve(ctx, in, true)
			if err != nil {
				res = CompoundResult{Input: in, Status: StatusError, Error: "API error: " + err.Error(), ResolvedAt: time.Now().UTC()}
			}
			results[idx] = res
		}(i, input)
	}
	wg.Wait()
	return results
}

func (r *SmilesResolver) Batch(ctx context.Context, inputs []string) ([]CompoundResult, error) {
	return batchResolve(ctx, inputs, r.resolve), nil
}

func (r *SmilesResolver) BatchWithProgress(ctx context.Context, inputs []string, onResolve func(done, total int)) ([]CompoundResult, error) {
	return r.Batch(ctx, inputs)
}
