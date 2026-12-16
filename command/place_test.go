package command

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
			code := Serve(context.Background(), []string{"--dir", t.TempDir(), "--place", writePlace(t, tt.body)},
				Stdio{In: strings.NewReader(""), Out: &bytes.Buffer{}, Err: &stderr}, Options{})
			if code != tt.wantCode {
				t.Errorf("serve = %d, want %d (stderr %q)", code, tt.wantCode, stderr.String())
			}
			if tt.wantErr != "" && !strings.Contains(stderr.String(), tt.wantErr) {
				t.Errorf("stderr = %q, want it to name %q", stderr.String(), tt.wantErr)
			}
		})
	}
}

// TestServeRefusesAPlaceFileInsideTheServedDirectory: the tools act in --dir,
// so a made part there could be rewritten by a call for the next start. It is
// refused whether it is named inside or reached through a link.
func TestServeRefusesAPlaceFileInsideTheServedDirectory(t *testing.T) {
	const body = `{"network":{"source":"made","mode":"none"}}`
	dir := t.TempDir()
	inside := filepath.Join(dir, "place.json")
	if err := os.WriteFile(inside, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "place.json")
	if err := os.Symlink(inside, link); err != nil {
		t.Fatal(err)
	}
	// A link inside the directory to a file outside it is refused too: the path as
	// written lies inside the directory, where a call could replace the link.
	outsideFile := writePlace(t, body)
	innerLink := filepath.Join(dir, "linked.json")
	if err := os.Symlink(outsideFile, innerLink); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, place string
		want        int
	}{
		{"inside", inside, 2},
		{"a link into it", link, 2},
		{"a link inside it to a file outside", innerLink, 2},
		{"outside", outsideFile, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			code := Serve(context.Background(), []string{"--dir", dir, "--place", tc.place}, Stdio{In: strings.NewReader(""), Out: &bytes.Buffer{}, Err: &stderr}, Options{})
			if code != tc.want {
				t.Fatalf("serve = %d, want %d (stderr %q)", code, tc.want, stderr.String())
			}
			if tc.want == 2 && !strings.Contains(stderr.String(), "outside the served directory") {
				t.Errorf("stderr = %q, want the reason", stderr.String())
			}
		})
	}
}
