package auth

import (
	"net/http/httptest"
	"testing"

	"github.com/danleong1/llm-gateway/internal/config"
)

func TestAuthenticate(t *testing.T) {
	key, hash, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	a, err := New([]config.Team{{ID: "search", Keys: []config.Key{{ID: "k1", Hash: hash, Models: []string{"fast"}}}}})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		header string
		ok     bool
	}{
		{"Bearer " + key, true},
		{"Bearer gw-wrong", false},
		{key, false}, // missing scheme
		{"", false},
	} {
		r := httptest.NewRequest("POST", "/", nil)
		if tc.header != "" {
			r.Header.Set("Authorization", tc.header)
		}
		p, err := a.Authenticate(r)
		if (err == nil) != tc.ok {
			t.Errorf("header %q: err = %v", tc.header, err)
		}
		if tc.ok && (p.Team.ID != "search" || p.Key.ID != "k1") {
			t.Errorf("wrong principal %+v", p)
		}
		if tc.ok && (!p.Allows("fast") || p.Allows("smart")) {
			t.Errorf("model allowlist not applied")
		}
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	if _, err := New([]config.Team{{ID: "t", Keys: []config.Key{{ID: "k", Hash: "plaintext"}}}}); err == nil {
		t.Error("unprefixed hash should be rejected")
	}
	h := HashKey("same")
	if _, err := New([]config.Team{{ID: "t", Keys: []config.Key{{ID: "a", Hash: h}, {ID: "b", Hash: h}}}}); err == nil {
		t.Error("duplicate hash should be rejected")
	}
}
