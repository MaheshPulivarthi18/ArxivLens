//go:build integration

// Paper metadata integration test for /v1/search hits (B-CITE, ADR-0025). It needs a migrated PostgreSQL + pgvector
// database and runs the production path (HybridSearch → fetchCandidates → hybridSearchSQL + scan + paperMetadata):
//
//	DATABASE_URL=postgres://... go test -tags integration -v -run TestSearchProvenancePaperMetadata ./internal/query/
package query

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"arxivlens/internal/db"
)

func TestSearchProvenancePaperMetadata(t *testing.T) {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set")
	}
	// A session time zone ahead of UTC, so a year taken in the session zone instead of UTC fails the meta.00004 row.
	// pgx passes an unknown connection-string parameter to the server as a runtime parameter.
	switch {
	case !strings.Contains(url, "://"):
		url += " timezone=Asia/Kolkata"
	case strings.Contains(url, "?"):
		url += "&timezone=Asia/Kolkata"
	default:
		url += "?timezone=Asia/Kolkata"
	}
	ctx := context.Background()
	d, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close) // registered first so it runs last, after the seed cleanup (t.Cleanup is LIFO)

	// One chunk per paper; every chunk and the query share one direction, so the vector arm returns all of them.
	// Category test.meta keeps other rows (TestHNSW's corpus, TestSearchProvenance's) out of both arms.
	vec := make([]float32, 768)
	for i := range vec {
		vec[i] = 0.036
	}
	lit := halfvecLiteral(vec)
	cleanup := func() {
		if _, err := d.Pool.Exec(ctx, `DELETE FROM papers WHERE arxiv_id LIKE 'meta.%'`); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	}
	cleanup()
	t.Cleanup(cleanup)

	type seedPaper struct {
		arxivID     string
		authors     string // SQL expression for papers.authors
		publishedAt string // SQL expression for papers.published_at
		wantAuthors []string
		wantYear    int
	}
	seed := []seedPaper{
		// AC1: known authors in arXiv order and the year
		{"meta.00001", `ARRAY['Ada Lovelace','Alan Turing']`, `'2017-06-12'::timestamptz`, []string{"Ada Lovelace", "Alan Turing"}, 2017},
		// stored order kept when it isn't alphabetical, so a sort (or any reorder) fails this row
		{"meta.00006", `ARRAY['Alan Turing','Ada Lovelace','Grace Hopper']`, `'2024-03-01'::timestamptz`, []string{"Alan Turing", "Ada Lovelace", "Grace Hopper"}, 2024},
		// AC1: NULL authors and the crawler's zero time (Go time.Time{}) are unknown
		{"meta.00002", `NULL`, `'0001-01-01 00:00:00+00'::timestamptz`, nil, 0},
		// a NULL element (hand-inserted row) is dropped instead of failing the scan; NULL date
		{"meta.00003", `ARRAY['Grace Hopper', NULL]::text[]`, `NULL`, []string{"Grace Hopper"}, 0},
		// empty array is unknown; the year is the UTC year (2016-12-31 21:00 UTC), not the session zone's (2017)
		{"meta.00004", `'{}'::text[]`, `'2017-01-01 02:00:00+05'::timestamptz`, nil, 2016},
		// a year before arXiv (1991) is unknown
		{"meta.00005", `ARRAY['Barbara Liskov']`, `'1990-12-31'::timestamptz`, []string{"Barbara Liskov"}, 0},
	}
	byID := map[string]seedPaper{}
	for i, p := range seed {
		var paperID int64
		if err := d.Pool.QueryRow(ctx, `INSERT INTO papers (arxiv_id, version, title, categories, authors, published_at)
			VALUES ($1, 1, $2, ARRAY['test.meta'], `+p.authors+`, `+p.publishedAt+`) RETURNING id`,
			p.arxivID, "Metadata "+p.arxivID).Scan(&paperID); err != nil {
			t.Fatalf("seed paper %s: %v", p.arxivID, err)
		}
		var chunkID int64
		content := "zyxmeta passage " + string(rune('a'+i))
		if err := d.Pool.QueryRow(ctx, `INSERT INTO paper_chunks (paper_id, chunk_index, content, content_hash)
			VALUES ($1, 0, $2, md5($2)) RETURNING id`, paperID, content).Scan(&chunkID); err != nil {
			t.Fatalf("seed chunk %s: %v", p.arxivID, err)
		}
		if _, err := d.Pool.Exec(ctx, `INSERT INTO chunk_embeddings (chunk_id, model, embedding) VALUES ($1, $2, $3::halfvec)`,
			chunkID, itModel, lit); err != nil {
			t.Fatalf("seed embedding %s: %v", p.arxivID, err)
		}
		byID[p.arxivID] = p
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/embed" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(EmbedResponse{Vectors: [][]float32{vec}, Dim: len(vec)})
	}))
	defer srv.Close()

	engine := NewSearchEngine(d, NewEmbedClient(srv.URL), itModel)
	hits, err := engine.HybridSearch(ctx, "zyxmeta", []string{"test.meta"}, 10, false)
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	var tz string
	if err := d.Pool.QueryRow(ctx, `SHOW timezone`).Scan(&tz); err != nil || tz != "Asia/Kolkata" {
		t.Fatalf("session timezone = %q (%v), want Asia/Kolkata", tz, err)
	}
	for _, h := range hits {
		b, _ := json.Marshal(h)
		t.Logf("METADATA arxiv_id=%s authors=%#v published_year=%d json=%s", h.ArxivID, h.Authors, h.PublishedYear, b)
	}

	if len(hits) != len(seed) {
		t.Fatalf("got %d hits, want %d", len(hits), len(seed))
	}
	seen := map[string]bool{}
	for _, h := range hits {
		p, ok := byID[h.ArxivID]
		if !ok || seen[h.ArxivID] {
			t.Fatalf("unexpected or repeated hit %s", h.ArxivID)
		}
		seen[h.ArxivID] = true
		if (h.Authors == nil) != (p.wantAuthors == nil) || !reflect.DeepEqual(h.Authors, p.wantAuthors) {
			t.Errorf("%s: Authors = %#v, want %#v", h.ArxivID, h.Authors, p.wantAuthors)
		}
		if h.PublishedYear != p.wantYear {
			t.Errorf("%s: PublishedYear = %d, want %d", h.ArxivID, h.PublishedYear, p.wantYear)
		}
		b, err := json.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		if hasKey := strings.Contains(string(b), `"authors"`); hasKey != (p.wantAuthors != nil) {
			t.Errorf("%s: json %s, authors key present = %v", h.ArxivID, b, hasKey)
		}
		if hasKey := strings.Contains(string(b), `"published_year"`); hasKey != (p.wantYear != 0) {
			t.Errorf("%s: json %s, published_year key present = %v", h.ArxivID, b, hasKey)
		}
	}
}
