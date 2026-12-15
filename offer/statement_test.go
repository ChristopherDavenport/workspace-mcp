package offer

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestAStatementFuncIsReadAtEachRead: a place made after the server starts is
// read at each read of the resource, not when the server is built.
func TestAStatementFuncIsReadAtEachRead(t *testing.T) {
	var made *workspace.Place
	srv, err := placeServer(t, t.TempDir(), ServeOptions{
		Statement: func(context.Context) (*workspace.Place, error) { return made, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	cs := placeClient(t, srv)
	if got := cs.InitializeResult().Instructions; got != "" {
		t.Errorf("instructions = %q, want none", got)
	}
	if !hasPlace(t, cs) {
		t.Fatalf("the listing has no %s resource", workspace.PlaceURI)
	}
	read := func() (*sdk.ReadResourceResult, error) {
		return cs.ReadResource(context.Background(), &sdk.ReadResourceParams{URI: workspace.PlaceURI})
	}
	if _, err := read(); err == nil || !strings.Contains(err.Error(), "not made yet") {
		t.Fatalf("the first read gave %v, want an error saying the place is not made yet", err)
	}
	want := madePlace()
	made = want
	res, err := read()
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Contents) != 1 || res.Contents[0].URI != workspace.PlaceURI || res.Contents[0].MIMEType != "application/json" {
		t.Fatalf("contents = %+v, want one application/json item at %s", res.Contents, workspace.PlaceURI)
	}
	var got workspace.Place
	if err := json.Unmarshal([]byte(res.Contents[0].Text), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, *want) {
		t.Errorf("served statement = %+v, want %+v", got, *want)
	}
}

// TestAStatementFuncGoesWithNeitherPlaceNorObserve: NewServer refuses the
// func beside a made place or the observation, since it is read instead.
func TestAStatementFuncGoesWithNeitherPlaceNorObserve(t *testing.T) {
	read := func(context.Context) (*workspace.Place, error) { return nil, nil }
	tests := []struct {
		name string
		o    ServeOptions
	}{
		{"with a made place", ServeOptions{Place: madePlace()}},
		{"with observation", ServeOptions{Observe: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := tt.o
			o.Statement = read
			if _, err := placeServer(t, t.TempDir(), o); err == nil {
				t.Errorf("NewServer accepted Statement %s, want an error", tt.name)
			}
		})
	}
}

// TestAStatementFuncsRefusalIsTheReadsError: a read the func refuses, or a
// place that does not validate, fails the read with an error.
func TestAStatementFuncsRefusalIsTheReadsError(t *testing.T) {
	boom := errors.New("the box is closed")
	tests := []struct {
		name string
		read func(context.Context) (*workspace.Place, error)
		want string // a substring of the read's error; empty is any error
	}{
		{"the func's error", func(context.Context) (*workspace.Place, error) { return nil, boom }, boom.Error()},
		{"a place that does not validate", func(context.Context) (*workspace.Place, error) {
			return &workspace.Place{Network: &workspace.Network{Source: workspace.SourceObserved, Mode: workspace.NetworkNone}}, nil
		}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, err := placeServer(t, t.TempDir(), ServeOptions{Statement: tt.read})
			if err != nil {
				t.Fatal(err)
			}
			cs := placeClient(t, srv)
			_, err = cs.ReadResource(context.Background(), &sdk.ReadResourceParams{URI: workspace.PlaceURI})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("the read gave %v, want an error containing %q", err, tt.want)
			}
		})
	}
}
