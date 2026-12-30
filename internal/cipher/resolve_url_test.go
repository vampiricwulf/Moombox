package cipher

import "testing"

func TestRawQueryParam(t *testing.T) {
	tests := []struct {
		name        string
		rawQuery    string
		key         string
		wantRaw     string
		wantDecoded string
	}{
		{
			name:        "simple value",
			rawQuery:    "n=abc123&foo=bar",
			key:         "n",
			wantRaw:     "abc123",
			wantDecoded: "abc123",
		},
		{
			name:        "percent-encoded slash",
			rawQuery:    "n=abc%2Fdef&foo=bar",
			key:         "n",
			wantRaw:     "abc%2Fdef",
			wantDecoded: "abc/def",
		},
		{
			name:        "percent-encoded equals",
			rawQuery:    "foo=bar&n=abc%3Ddef",
			key:         "n",
			wantRaw:     "abc%3Ddef",
			wantDecoded: "abc=def",
		},
		{
			name:        "percent-encoded percent",
			rawQuery:    "n=abc%25def&other=1",
			key:         "n",
			wantRaw:     "abc%25def",
			wantDecoded: "abc%def",
		},
		{
			name:        "multiple special chars",
			rawQuery:    "n=eabGF%2Fps%25UK%3DuWHXGh6FR4&x=1",
			key:         "n",
			wantRaw:     "eabGF%2Fps%25UK%3DuWHXGh6FR4",
			wantDecoded: "eabGF/ps%UK=uWHXGh6FR4",
		},
		{
			name:        "first param",
			rawQuery:    "n=first&a=second",
			key:         "n",
			wantRaw:     "first",
			wantDecoded: "first",
		},
		{
			name:        "missing key",
			rawQuery:    "foo=bar&baz=qux",
			key:         "n",
			wantRaw:     "",
			wantDecoded: "",
		},
		{
			name:        "empty query",
			rawQuery:    "",
			key:         "n",
			wantRaw:     "",
			wantDecoded: "",
		},
		{
			name:        "similar key name not matched",
			rawQuery:    "nn=wrong&sn=also_wrong&n=right",
			key:         "n",
			wantRaw:     "right",
			wantDecoded: "right",
		},
		{
			name:        "empty value",
			rawQuery:    "n=&foo=bar",
			key:         "n",
			wantRaw:     "",
			wantDecoded: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRaw, gotDecoded := RawQueryParam(tt.rawQuery, tt.key)
			if gotRaw != tt.wantRaw {
				t.Errorf("raw: got %q, want %q", gotRaw, tt.wantRaw)
			}
			if gotDecoded != tt.wantDecoded {
				t.Errorf("decoded: got %q, want %q", gotDecoded, tt.wantDecoded)
			}
		})
	}
}
