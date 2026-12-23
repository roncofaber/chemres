# Chemical Resolver

A lightweight web app for resolving chemical identifiers via the [PubChem REST API](https://pubchem.ncbi.nlm.nih.gov/).

**Live:** [chemres.app](https://chemres.app)

Accepts **SMILES**, **names**, **CAS numbers**, **InChIKeys**, and **InChI**. Type any of them and get back the compound's preferred name, IUPAC name, molecular formula, molecular weight, canonical SMILES, InChIKey, CAS number, 2D and 3D structure, GHS hazard data, and synonyms.

## Features

- **Auto-detection**: SMILES, names, CAS numbers, InChIKeys, and InChI are routed automatically
- **Autocomplete**: name suggestions with keyboard navigation as you type
- **Batch mode**: paste a list or upload a text, Excel (`.xlsx`) or ChemDraw reaction (`.cdxml`) file to get results in an interactive table
- **Retry**: re-resolve individual failed batch entries without re-running the whole batch
- **CSV export**: export batch results to a file
- **2D structure rendering**: chemical structures rendered using SmilesDrawer can be downloaded as SVG or copied as PNG
- **3D structures**: interactive viewer using 3Dmol.js, with SDF and XYZ downloads
- **GHS hazards**: pictograms, hazard statements and precautionary codes

## API

A JSON API is available at `https://chemres.app/api/v1/`. All endpoints support CORS.

### Resolve a single compound

```bash
curl -X POST https://chemres.app/api/v1/resolve \
  -H "Content-Type: application/json" \
  -d '{"input": "acetone"}'
```

### Batch resolve (up to 500 compounds per request; the web UI allows up to 1000)

```bash
curl -X POST https://chemres.app/api/v1/batch \
  -H "Content-Type: application/json" \
  -d '{"inputs": ["acetone", "water", "CCO"]}'
```

### Autocomplete

```bash
curl "https://chemres.app/api/v1/suggest?q=acet"
```

### Download a 3D conformer

```bash
curl "https://chemres.app/api/v1/conformer?cid=702&format=xyz"
```

`format` is `sdf` (default) or `xyz`.

Responses use snake_case JSON fields (`input`, `cid`, `iupac`, `formula`, `mw`, `cas`, `inchikey`, `canonical_smiles`, `isomeric_smiles`, `common_name`, `synonyms`, `resolved_at`, `error`, `status`). Inputs are limited to 5000 characters each. Requests are rate-limited to 4 req/s per IP via the PubChem API.

## Deployment

A live version of the app is available at [chemres.app](https://chemres.app). The app can also be run locally as a stateless Go binary. Run it locally with Go, Docker or deploy it on any platform that runs Docker containers.

## Running locally

```sh
go run .
```

Requires Go 1.26 or newer, and [Open Babel](https://openbabel.org/) (`obabel`) for ChemDraw uploads.

Opens on [http://localhost:8080](http://localhost:8080). Set `PORT` to change the port.

## Running with Docker

```sh
docker build -t chemres .
docker run -p 8080:8080 chemres
```

## Attribution

- **[PubChem REST API](https://pubchem.ncbi.nlm.nih.gov/)**: compound data, properties, and synonyms (National Library of Medicine / NIH)
- **[3Dmol.js](https://3dmol.org/)**: 3D structure rendering
- **[SmilesDrawer](https://github.com/reymond-group/smilesDrawer)**: 2D structure rendering [^1]

[^1]: Probst, D & Reymond, J.-L. (2017). *SmilesDrawer: Parsing and Drawing SMILES-Encoded Molecular Structures Using Client-Side JavaScript.* Journal of Chemical Information and Modeling. 58. DOI: [10.1021/acs.jcim.7b00425](https://doi.org/10.1021/acs.jcim.7b00425)