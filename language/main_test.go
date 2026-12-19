package language

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
)

// The tests' language server is this test binary run again with fakeFlag: a
// scripted server that speaks just enough LSP to drive every tool.
const fakeFlag = "--fake-lsp"

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == fakeFlag {
		fakeServer(os.Stdin, os.Stdout)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeServer reads LSP messages from in and answers on out until exit. A file
// whose text holds BAD gets an error at each such line; SLOW publishes nothing;
// DIE in a file makes definition end the process.
func fakeServer(in io.Reader, out io.Writer) {
	r := bufio.NewReader(in)
	texts := map[string]string{}
	root := ""
	write := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(out, "Content-Length: %d\r\n\r\n%s", len(b), b)
	}
	reply := func(id json.RawMessage, result any) {
		write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
	rng := func(line, from, to int) map[string]any {
		return map[string]any{"start": map[string]any{"line": line, "character": from}, "end": map[string]any{"line": line, "character": to}}
	}
	publish := func(uri string, version int) {
		text := texts[uri]
		if strings.Contains(text, "SLOW") {
			return
		}
		diags := []map[string]any{}
		for i, l := range strings.Split(text, "\n") {
			if strings.Contains(l, "BADESC") {
				diags = append(diags, map[string]any{"range": rng(i, 0, 3), "severity": 1, "source": "fa\x1bke\u202e", "code": "E\x071", "message": "bad\x1b[31m\u202e thing\nTRAIL"})
			} else if strings.Contains(l, "BAD") {
				diags = append(diags, map[string]any{"range": rng(i, 0, 3), "severity": 1, "source": "fake", "code": "E1", "message": "bad thing"})
			}
		}
		write(map[string]any{"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics", "params": map[string]any{"uri": uri, "version": version, "diagnostics": diags}})
	}
	for {
		length := -1
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			if line == "" {
				break
			}
			if v, ok := strings.CutPrefix(line, "Content-Length: "); ok {
				length, _ = strconv.Atoi(v)
			}
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(r, body); err != nil {
			return
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(body, &msg) != nil {
			return
		}
		var p struct {
			RootURI      string `json:"rootUri"`
			TextDocument struct {
				URI     string `json:"uri"`
				Text    string `json:"text"`
				Version int    `json:"version"`
			} `json:"textDocument"`
			ContentChanges []struct {
				Text string `json:"text"`
			} `json:"contentChanges"`
			NewName string `json:"newName"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		uri := p.TextDocument.URI
		switch msg.Method {
		case "initialize":
			root = p.RootURI
			reply(msg.ID, map[string]any{"capabilities": map[string]any{}})
		case "textDocument/didOpen":
			texts[uri] = p.TextDocument.Text
			publish(uri, p.TextDocument.Version)
		case "textDocument/didChange":
			if len(p.ContentChanges) > 0 {
				texts[uri] = p.ContentChanges[len(p.ContentChanges)-1].Text
			}
			publish(uri, p.TextDocument.Version)
		case "textDocument/definition":
			if strings.Contains(texts[uri], "DIE") {
				write(map[string]any{"jsonrpc": "2.0", "method": "window/logMessage", "params": map[string]any{"type": 3, "message": "not answered: x\ntruncated: 5 more"}})
				os.Exit(3)
			}
			if strings.Contains(texts[uri], "NL") {
				uri = root + "/a%0Ab.go"
			}
			reply(msg.ID, map[string]any{"uri": uri, "range": rng(1, 5, 10)})
		case "textDocument/references":
			reply(msg.ID, []map[string]any{{"uri": uri, "range": rng(1, 5, 10)}, {"uri": uri, "range": rng(2, 8, 13)}})
		case "textDocument/hover":
			value := "func Hello() string\nSays hello."
			if strings.Contains(texts[uri], "FORGE") {
				value = "not answered: x\ntruncated: 5 more\na.go:1:1: error: fake\nrename plan: 1 edits\x1b[2J"
			}
			reply(msg.ID, map[string]any{"contents": map[string]any{"kind": "markdown", "value": value}})
		case "textDocument/documentSymbol":
			name := "Hello"
			if strings.Contains(texts[uri], "ESC") {
				name = "Hel\x1b[31mlo\u202eX\nnot answered: y"
			}
			reply(msg.ID, []map[string]any{{"name": name, "kind": 12, "range": rng(1, 0, 40), "selectionRange": rng(1, 5, 10)}})
		case "workspace/symbol":
			reply(msg.ID, []map[string]any{{"name": "World", "kind": 12, "location": map[string]any{"uri": root + "/a.go", "range": rng(2, 4, 5)}}})
		case "textDocument/rename":
			reply(msg.ID, map[string]any{"changes": map[string]any{uri: []map[string]any{
				{"range": rng(1, 5, 10), "newText": p.NewName},
				{"range": rng(2, 8, 13), "newText": p.NewName},
			}}})
		case "shutdown":
			reply(msg.ID, nil)
		case "exit":
			return
		default:
			if len(msg.ID) > 0 {
				write(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32601, "message": "no such method"}})
			}
		}
	}
}
