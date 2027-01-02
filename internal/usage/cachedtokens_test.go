/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package usage

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// said writes a count as a test message shows it, so that an absent one and zero cannot look alike.
func said(n *int64) string {
	if n == nil {
		return "not reported"
	}
	return fmt.Sprint(*n)
}

// The cached count is the engine's own or it is absent, and a response without one is never read as a cache miss.
// Mutations that turn this red: default the count to 0, or drop the comparison with the prompt's tokens.
func TestMeterReadsTheCachedInputTokens(t *testing.T) {
	const counts = `"prompt_tokens":100,"completion_tokens":5`
	for name, tc := range map[string]struct{ usage, want string }{
		"a hit":                      {counts + `,"prompt_tokens_details":{"cached_tokens":64}`, "64"},
		"the whole prompt":           {counts + `,"prompt_tokens_details":{"cached_tokens":100}`, "100"},
		"a miss the engine reported": {counts + `,"prompt_tokens_details":{"cached_tokens":0}`, "0"},
		"no details":                 {counts, "not reported"},
		"null details":               {counts + `,"prompt_tokens_details":null`, "not reported"},
		"details without the count":  {counts + `,"prompt_tokens_details":{"audio_tokens":3}`, "not reported"},
		"a null count":               {counts + `,"prompt_tokens_details":{"cached_tokens":null}`, "not reported"},
		"more than the prompt":       {counts + `,"prompt_tokens_details":{"cached_tokens":101}`, "not reported"},
		"a negative count":           {counts + `,"prompt_tokens_details":{"cached_tokens":-1}`, "not reported"},
		"a count of the wrong type":  {counts + `,"prompt_tokens_details":{"cached_tokens":"64"}`, "not reported"},
		"details of the wrong type":  {counts + `,"prompt_tokens_details":"64"`, "not reported"},
	} {
		t.Run(name, func(t *testing.T) {
			for shape, body := range map[string]string{
				"body":   `{"choices":[],"usage":{` + tc.usage + `}}`,
				"stream": "data: {\"choices\":[],\"usage\":{" + tc.usage + "}}\n\ndata: [DONE]\n\n",
			} {
				got := feed(body)
				if said(got.CachedInputTokens) != tc.want {
					t.Errorf("%s: cached %s, want %s", shape, said(got.CachedInputTokens), tc.want)
				}
				// A details object nobody can read must not cost the tenant's record its token counts.
				if got.InputTokens != 100 || got.OutputTokens != 5 || got.Accuracy != AccuracyEngineFinal {
					t.Errorf("%s: the counts beside it were lost: %+v", shape, got)
				}
			}
		})
	}
}

// cachedRec is a record whose engine reported n cached input tokens.
func cachedRec(id string, input, n int64) Record {
	r := rec(id, "t", OutcomeCompleted, input, 1, t0)
	r.CachedInputTokens = &n
	return r
}

// A reported zero and no report stay apart in the file, in the spool and in the export.
// Mutation that turns this red: write the count with omitempty on a plain integer.
func TestTheCachedCountKeepsZeroApartFromNotReported(t *testing.T) {
	recs := []Record{cachedRec("hit", 100, 64), cachedRec("miss", 100, 0), rec("silent", "t", OutcomeCompleted, 100, 1, t0)}
	want := []string{"64", "0", "not reported"}
	s := openTemp(t)
	mustAppend(t, s, recs...)
	page, err := s.After(context.Background(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range page.Records {
		if said(r.CachedInputTokens) != want[i] {
			t.Errorf("%s was exported as %s, want %s", r.EntryID, said(r.CachedInputTokens), want[i])
		}
		// A row without the count reads on the wire as it did before the count existed.
		raw, _ := json.Marshal(r)
		if strings.Contains(string(raw), "cachedInputTokens") != (want[i] != "not reported") {
			t.Errorf("%s went out as %s", r.EntryID, raw)
		}
		frame, err := encodeFrame(recs[i])
		if err != nil {
			t.Fatal(err)
		}
		back, err := decodePayload(frame[frameHeader:])
		if err != nil || said(back.CachedInputTokens) != want[i] {
			t.Errorf("%s came back from the spool as %s (%v), want %s", r.EntryID, said(back.CachedInputTokens), err, want[i])
		}
	}
}

// The file itself refuses a count that cannot be true, so no copy of it can show a hit rate above one.
func TestSchemaRefusesACachedCountAboveTheInput(t *testing.T) {
	s := openTemp(t)
	for _, bad := range []int64{-1, 101} {
		if _, err := s.Append([]Record{cachedRec("x", 100, bad)}); err == nil {
			t.Errorf("%d cached of 100 was stored", bad)
		}
	}
}

// A file from before the count keeps its rows and its version, and both ways of opening it read them as not reported.
// Mutations that turn this red: give the column a default of 0, or select it from a file that lacks it.
func TestALedgerWithoutTheCachedCountStillOpens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	mustAppend(t, s, rec("old", "t", OutcomeCompleted, 5, 6, t0))
	if _, err := s.db.Exec(`ALTER TABLE usage_records DROP COLUMN cached_input_tokens`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	// Reading comes first, because opening for writing adds the column.
	archived, err := OpenForRead(path)
	if err != nil {
		t.Fatalf("an archived ledger without the column was refused: %v", err)
	}
	page, err := archived.page(context.Background(), 0, 10, false)
	if err != nil || len(page.Records) != 1 || page.Records[0].CachedInputTokens != nil {
		t.Errorf("archived rows %+v (%v)", page.Records, err)
	}
	_ = archived.Close()
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if page, err = s.After(context.Background(), 0, 10); err != nil || len(page.Records) != 1 || page.Records[0].CachedInputTokens != nil {
		t.Errorf("upgraded rows %+v (%v)", page.Records, err)
	}
	mustAppend(t, s, cachedRec("new", 100, 64))
	var version int
	if err := s.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil || version != schemaVersion {
		t.Errorf("version after adding the column %d (%v)", version, err)
	}
}

// The invoice reads an export with and without the count, and refuses one that cannot be true.
// Mutation that turns this red: leave the field among the required ones.
func TestReadExportTakesAnOptionalCachedCount(t *testing.T) {
	s := openTemp(t)
	mustAppend(t, s, cachedRec("hit", 100, 64), rec("silent", "t", OutcomeCompleted, 100, 1, t0))
	page, err := s.After(context.Background(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(page)
	if got, err := ReadExport(strings.NewReader(string(raw))); err != nil || len(got.Rows) != 2 {
		t.Fatalf("read %d rows (%v)", len(got.Rows), err)
	}
	bad := strings.Replace(string(raw), `"cachedInputTokens":64`, `"cachedInputTokens":101`, 1)
	if _, err := ReadExport(strings.NewReader(bad)); err == nil {
		t.Error("an export with more cached than input tokens was read")
	}
}
