package resolver

import (
	"context"
	"fmt"
	"io"
	"net/http"
)

const maxConformerSize = 10 << 20

// conformerClient serves direct PubChem file downloads that sit outside the
// Resolver interface.
var conformerClient = newPubchemClient()

// FetchConformerSDF downloads the 3D conformer SDF for a CID. Returns
// ErrNotFound when PubChem has no 3D conformer for the compound.
func FetchConformerSDF(ctx context.Context, cid string) ([]byte, error) {
	return conformerClient.fetchConformerSDF(ctx, cid)
}

func (c *pubchemClient) fetchConformerSDF(ctx context.Context, cid string) ([]byte, error) {
	u := fmt.Sprintf("%s/compound/cid/%s/SDF?record_type=3d", c.baseURL, cid)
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
		return nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("conformer fetch returned %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxConformerSize))
}
