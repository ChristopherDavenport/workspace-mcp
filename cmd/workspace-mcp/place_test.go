package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// writePlace writes body to a file in a fresh directory and returns its path.
func writePlace(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "place.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestLoadPlaceAcceptsOnlyAValidMadePart pins loadPlace: a valid made part
// loads, members the type does not know are ignored, and anything else is
// refused with the reason.
func TestLoadPlaceAcceptsOnlyAValidMadePart(t *testing.T) {
	tests := []struct {
		name    string
		body    string // the file's content; "" with missing is no file
		missing bool
		wantErr string // a substring of the error; "" for none
		network bool   // the loaded part's network mode is none
	}{
		{
			name:    "a valid made part loads, and unknown members are ignored",
			body:    `{"network":{"source":"made","mode":"none"},"future":{"x":1}}`,
			network: true,
		},
		{name: "a missing file is refused", missing: true, wantErr: "no such file"},
		{name: "a file that is not JSON is refused", body: `{"network":`, wantErr: "not a place statement"},
		{
			name:    "an invalid statement is refused",
			body:    `{"network":{"source":"observed","mode":"none"}}`,
			wantErr: "network",
		},
		{
			name:    "an observed toolchain is not a made item",
			body:    `{"toolchains":[{"source":"observed","name":"go","version":"go1.26.12"}]}`,
			wantErr: "a made part has no toolchains",
		},
		{
			name:    "a declared note is not a made item",
			body:    `{"notes":[{"source":"declared","text":"Run make check."}]}`,
			wantErr: `note: source "declared" is not made`,
		},
		{
			name:    "an observed ecosystem is not a made item",
			body:    `{"ecosystems":[{"name":"go","source":"observed"}]}`,
			wantErr: `ecosystem "go": source "observed" is not made`,
		},
		{
			name:    "a declared member is not a made item",
			body:    `{"files":{"source":"declared"}}`,
			wantErr: `files: source "declared"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writePlace(t, tt.body)
			if tt.missing {
				path = filepath.Join(t.TempDir(), "absent.json")
			}
			p, err := loadPlace(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("loadPlace error = %v, want one containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadPlace: %v", err)
			}
			if tt.network && (p.Network == nil || p.Network.Mode != workspace.NetworkNone) {
				t.Errorf("loaded network = %+v, want mode none", p.Network)
			}
		})
	}
}

// TestServeRefusesAPlaceFileThatIsNotValid pins serve's flag: an invalid made
// part is a usage error (status 2) that names the flag, and a valid one serves
// and ends at the input's end.
func TestServeRefusesAPlaceFileThatIsNotValid(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantCode int
		wantErr  string
	}{
		{name: "a valid part serves", body: `{"network":{"source":"made","mode":"none"}}`, wantCode: 0},
		{name: "an invalid part is refused", body: `{"network":{"source":"observed","mode":"none"}}`, wantCode: 2, wantErr: "--place"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer
			code := serve(context.Background(), []string{"--dir", t.TempDir(), "--place", writePlace(t, tt.body)},
				strings.NewReader(""), &bytes.Buffer{}, &stderr)
			if code != tt.wantCode {
				t.Errorf("serve = %d, want %d (stderr %q)", code, tt.wantCode, stderr.String())
			}
			if tt.wantErr != "" && !strings.Contains(stderr.String(), tt.wantErr) {
				t.Errorf("stderr = %q, want it to name %q", stderr.String(), tt.wantErr)
			}
		})
	}
}
