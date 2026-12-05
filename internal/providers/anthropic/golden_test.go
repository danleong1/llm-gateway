package anthropic

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/danleong1/llm-gateway/internal/providers"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

const goldenCreated = 1700000000

// goldenCases returns the case names in dir whose input file ends in suffix.
func goldenCases(t *testing.T, dir, suffix string) []string {
	t.Helper()
	inputs, err := filepath.Glob(filepath.Join(dir, "*"+suffix))
	if err != nil || len(inputs) == 0 {
		t.Fatalf("no %s cases in %s: %v", suffix, dir, err)
	}
	cases := make([]string, len(inputs))
	for i, in := range inputs {
		cases[i] = strings.TrimSuffix(in, suffix)
	}
	return cases
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// checkGolden compares got with the golden file at path after decoding both,
// so formatting and key order do not matter. With -update it rewrites the file.
func checkGolden(t *testing.T, path string, got any) {
	t.Helper()
	if *update {
		data, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var gotValue, wantValue any
	if err := json.Unmarshal(gotJSON, &gotValue); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(readFile(t, path), &wantValue); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		pretty, _ := json.MarshalIndent(got, "", "  ")
		t.Errorf("%s differs (run go test -update to accept); got:\n%s", path, pretty)
	}
}

type goldenError struct {
	Status    int    `json:"status"`
	Retryable bool   `json:"retryable"`
	Message   string `json:"message"`
}

func TestTranslateRequestGolden(t *testing.T) {
	for _, c := range goldenCases(t, "testdata/requests", ".openai.json") {
		t.Run(filepath.Base(c), func(t *testing.T) {
			r := parse(t, string(readFile(t, c+".openai.json")))
			// A case expects either a request (.anthropic.json) or an error
			// (.error.json); the other file must not exist.
			golden, other := c+".anthropic.json", c+".error.json"
			mreq, err := translateRequest(r, "claude-test", 1024, false)
			var got any = mreq
			if err != nil {
				var pe *providers.Error
				if !errors.As(err, &pe) {
					t.Fatalf("want *providers.Error, got %v", err)
				}
				got = goldenError{Status: pe.Status, Retryable: pe.Retryable, Message: pe.Message}
				golden, other = other, golden
			}
			if *update {
				if err := os.Remove(other); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			} else if _, err := os.Stat(other); err == nil {
				t.Errorf("%s exists but the case produced %s", other, filepath.Base(golden))
			}
			checkGolden(t, golden, got)
		})
	}
}

func TestTranslateResponseGolden(t *testing.T) {
	for _, c := range goldenCases(t, "testdata/responses", ".anthropic.json") {
		t.Run(filepath.Base(c), func(t *testing.T) {
			var m messagesResponse
			if err := json.Unmarshal(readFile(t, c+".anthropic.json"), &m); err != nil {
				t.Fatal(err)
			}
			got, err := translateResponse(&m, goldenCreated)
			if err != nil {
				t.Fatal(err)
			}
			checkGolden(t, c+".openai.json", got)
		})
	}
}

// replayStream feeds an Anthropic SSE fixture through the stream translator
// and returns every chunk it yields.
func replayStream(t *testing.T, path string) []*providers.Chunk {
	t.Helper()
	body := io.NopCloser(bytes.NewReader(readFile(t, path)))
	st := &stream{name: "anthropic", body: body, sse: providers.NewSSEReader(body), created: goldenCreated}
	var chunks []*providers.Chunk
	for {
		c, err := st.Next()
		if errors.Is(err, io.EOF) {
			return chunks
		}
		if err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, c)
	}
}

func TestStreamGolden(t *testing.T) {
	for _, c := range goldenCases(t, "testdata/streams", ".anthropic.sse") {
		t.Run(filepath.Base(c), func(t *testing.T) {
			chunks := replayStream(t, c+".anthropic.sse")
			golden := c + ".openai.jsonl"
			if *update {
				var out bytes.Buffer
				for _, ch := range chunks {
					out.Write(ch.Data)
					out.WriteByte('\n')
				}
				if err := os.WriteFile(golden, out.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want := strings.Split(strings.TrimSuffix(string(readFile(t, golden)), "\n"), "\n")
			if len(chunks) != len(want) {
				t.Fatalf("got %d chunks, %s has %d", len(chunks), golden, len(want))
			}
			for i, ch := range chunks {
				var gotValue, wantValue any
				if err := json.Unmarshal(ch.Data, &gotValue); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal([]byte(want[i]), &wantValue); err != nil {
					t.Fatalf("%s line %d: %v", golden, i+1, err)
				}
				if !reflect.DeepEqual(gotValue, wantValue) {
					t.Errorf("%s line %d (run go test -update to accept):\n got %s\nwant %s", golden, i+1, ch.Data, want[i])
				}
			}
		})
	}
}
