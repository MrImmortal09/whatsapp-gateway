package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
)

func get(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func TestDocs(t *testing.T) {
	g, _, srv := newTestGateway(t)
	base := g.cfg.PublicOrigin

	res, page := get(t, srv.URL+"/docs")
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("/docs: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	if !strings.Contains(res.Header.Get("Content-Security-Policy"), "default-src 'none'") ||
		res.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("/docs headers: %v", res.Header)
	}
	for _, want := range []string{"<title>WhatsApp gateway API</title>", `href="#errors"`, "<table>",
		base + "/v1/messages", "Version " + version} {
		if !strings.Contains(page, want) {
			t.Errorf("/docs has no %q", want)
		}
	}
	if strings.Contains(page, "%%") || strings.Contains(page, "<script") {
		t.Error("/docs has a placeholder or a script")
	}

	_, md := get(t, srv.URL+"/docs.md")
	res, llms := get(t, srv.URL+"/llms.txt")
	if md != llms || !strings.HasPrefix(md, "# WhatsApp gateway API") || res.StatusCode != 200 {
		t.Fatalf("/docs.md and /llms.txt differ or are wrong (%d)", res.StatusCode)
	}

	// Every route for apps is documented, in the page and in the OpenAPI description.
	res, raw := get(t, srv.URL+"/openapi.json")
	var spec struct {
		Info    struct{ Version string }
		Servers []struct{ URL string }
		Paths   map[string]map[string]any
	}
	if err := json.Unmarshal([]byte(raw), &spec); err != nil || res.StatusCode != 200 {
		t.Fatalf("/openapi.json: %d %v", res.StatusCode, err)
	}
	if spec.Info.Version != version || len(spec.Servers) != 1 || spec.Servers[0].URL != base {
		t.Fatalf("openapi info %+v servers %+v", spec.Info, spec.Servers)
	}
	routes := map[string]string{ // as registered in routes(), {param} named as in the docs
		"GET /health": "/health", "GET /v1/status": "/v1/status", "POST /v1/messages": "/v1/messages",
		"POST /v1/calls": "/v1/calls", "GET /v1/calls/{id}": "/v1/calls/{id}", "GET /v1/groups": "/v1/groups",
		"GET /v1/groups/{id}": "/v1/groups/{id}", "GET /v1/chats": "/v1/chats",
		"GET /v1/chats/{id}/messages": "/v1/chats/{id}/messages",
		"POST /api/sendText":          "/api/sendText", "GET /api/isConnected": "/api/isConnected",
	}
	for route, path := range routes {
		method := strings.ToLower(strings.SplitN(route, " ", 2)[0])
		if _, ok := spec.Paths[path][method]; !ok {
			t.Errorf("openapi.json lacks %s", route)
		}
		if !strings.Contains(md, "`"+route+"`") && !strings.Contains(md, "### "+route) {
			t.Errorf("the docs lack %s", route)
		}
	}
	if len(spec.Paths) != len(routes) {
		t.Errorf("openapi.json has %d paths, want %d", len(spec.Paths), len(routes))
	}
	// Every error code the API answers with is explained.
	for _, code := range []string{"bad_request", "bad_recipient", "not_on_whatsapp", "text_too_long", "unauthorized",
		"key_disabled", "address_not_allowed", "recipient_not_allowed", "calls_not_allowed", "chats_not_allowed",
		"not_found", "rate_limited", "too_many_calls", "locked_out", "internal", "send_failed", "whatsapp_failed",
		"call_failed", "whatsapp_unavailable", "calls_unavailable"} {
		if !strings.Contains(md, "| `"+code+"` |") || !strings.Contains(raw, `"`+code+`"`) {
			t.Errorf("error code %s isn't in both the docs' table and openapi.json", code)
		}
	}

	res, py := get(t, srv.URL+"/docs/whatsapp_gateway_mcp.py")
	if res.StatusCode != 200 || !strings.Contains(py, `"read_messages"`) {
		t.Fatalf("MCP server: %d", res.StatusCode)
	}
	if res, _ := get(t, srv.URL+"/docs/style.css"); res.StatusCode != 200 {
		t.Fatalf("style: %d", res.StatusCode)
	}
	if res, _ := get(t, srv.URL+"/docs/nothing"); res.StatusCode != 404 {
		t.Fatalf("/docs/nothing: %d", res.StatusCode)
	}
}

// The docs list every route registered for apps: a new route without docs fails here.
func TestDocsCoverRoutes(t *testing.T) {
	src, err := readSource("api.go")
	if err != nil {
		t.Fatal(err)
	}
	md := docsMarkdown
	for _, m := range regexp.MustCompile(`mux\.HandleFunc\("((?:GET|POST) )?(/(?:v1|api|health)[^"]*)"`).FindAllStringSubmatch(src, -1) {
		path := regexp.MustCompile(`\{[a-z]+\}`).ReplaceAllString(m[2], "{id}")
		if !strings.Contains(md, path) {
			t.Errorf("docs/api.md doesn't mention %s", path)
		}
	}
}

func readSource(name string) (string, error) {
	b, err := os.ReadFile(name)
	return string(b), err
}
