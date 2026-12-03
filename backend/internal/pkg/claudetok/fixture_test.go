// Ported from ctok tests by Sander Land, MIT license.
package claudetok

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"os"
	"testing"
)

func TestCorpusCounts(t *testing.T) {
	// These are the published v5 observations where ctok 1.4.0 itself differs.
	// Assert the Python result and make each discrepancy explicit.
	deltaBytes, err := os.ReadFile("testdata/v5_ctok_deltas.json")
	if err != nil {
		t.Fatal(err)
	}
	var deltas map[string]map[string]int
	if err := json.Unmarshal(deltaBytes, &deltas); err != nil {
		t.Fatal(err)
	}
	for _, corpus := range []struct {
		name, key string
		size      int
	}{{"udhr", "f", 501}, {"rosetta", "id", 1741}, {"rosetta_holdout", "id", 250}, {"multipl_e", "lang", 22}} {
		t.Run(corpus.name, func(t *testing.T) {
			raw, err := os.ReadFile("testdata/" + corpus.name + "_counts.json")
			if err != nil {
				t.Fatal(err)
			}
			counts := map[string]struct {
				Counts map[string]int `json:"counts"`
			}{}
			if err = json.Unmarshal(raw, &counts); err != nil {
				t.Fatal(err)
			}
			file, err := os.Open("testdata/" + corpus.name + ".jsonl.gz")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = file.Close() }()
			z, err := gzip.NewReader(file)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = z.Close() }()
			scanner := bufio.NewScanner(z)
			scanner.Buffer(make([]byte, 4096), 20*1024*1024)
			n := 0
			bad := map[Family]int{}
			seenDeltas := 0
			for scanner.Scan() {
				var row map[string]json.RawMessage
				if err = json.Unmarshal(scanner.Bytes(), &row); err != nil {
					t.Fatal(err)
				}
				var id, text string
				if err = json.Unmarshal(row[corpus.key], &id); err != nil {
					t.Fatal(err)
				}
				if err = json.Unmarshal(row["text"], &text); err != nil {
					t.Fatal(err)
				}
				for key, fam := range map[string]Family{"v3": FamilyV3, "v4.7": FamilyV47, "v5": FamilyV48} {
					expected, ok := counts[key].Counts[id]
					if !ok {
						t.Fatalf("missing count %s %s", key, id)
					}
					got, err := CountMessage(text, fam)
					if err != nil {
						t.Fatal(err)
					}
					if fam == FamilyV48 && deltas[corpus.name][id] != 0 {
						rules := MessageRulesForModel("claude-opus-5")
						trimmed, err := CountText(rules.Text("user", text), rules.Family)
						if err != nil || trimmed+rules.Frame != expected {
							t.Errorf("Opus 5 correction %s got %d, want %d (%v)", id, trimmed+rules.Frame, expected, err)
						}
						expected += deltas[corpus.name][id]
						seenDeltas++
					}
					if got != expected {
						bad[fam]++
						if bad[fam] <= 5 {
							t.Errorf("%s %s got %d want %d", fam, id, got, expected)
						}
					}
				}
				n++
			}
			if err = scanner.Err(); err != nil {
				t.Fatal(err)
			}
			if n != corpus.size {
				t.Errorf("rows %d want %d", n, corpus.size)
			}
			if seenDeltas != len(deltas[corpus.name]) {
				t.Errorf("found %d known v5 discrepancies, expected %d", seenDeltas, len(deltas[corpus.name]))
			}
			t.Logf("rows=%d Python mismatches=%v, known v5 observed discrepancies=%d", n, bad, seenDeltas)
		})
	}
}

func TestExtraAgainstPython(t *testing.T) {
	raw, err := os.ReadFile("testdata/extra.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Text   string         `json:"text"`
		Counts map[string]int `json:"counts"`
	}
	if err = json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	for i, row := range rows {
		for version, f := range map[string]Family{"3.0": FamilyV3, "4.7": FamilyV47, "4.8": FamilyV48} {
			got, err := CountMessage(row.Text, f)
			if err != nil {
				t.Fatal(err)
			}
			if got != row.Counts[version] {
				t.Errorf("row %d family %s got %d want %d", i, f, got, row.Counts[version])
			}
		}
	}
}
