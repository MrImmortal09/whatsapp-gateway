package main

import (
	"bytes"
	_ "embed"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// The public docs: how apps and agents use the API, with no sign-in. The same text is
// served as a page (/docs), as Markdown (/docs.md and /llms.txt, for agents), and as an
// OpenAPI description (/openapi.json). The gateway's address and limits are filled in.

var (
	//go:embed docs/api.md
	docsMarkdown string
	//go:embed docs/openapi.json
	docsOpenAPI string
	//go:embed docs/docs.css
	docsCSS []byte
	//go:embed docs/page.html
	docsPageHTML string
	//go:embed integrations/hermes/whatsapp_gateway_mcp.py
	docsMCPServer []byte
)

type docsSite struct {
	markdown, openAPI []byte
	page              []byte
}

var (
	docsOnce  sync.Once
	docsBuilt *docsSite
)

// docs builds the docs once, for this gateway's address and settings.
func (g *gateway) docs() *docsSite {
	docsOnce.Do(func() {
		d, err := buildDocs(g.cfg)
		if err != nil {
			log.Printf("building the docs: %v", err)
			d = &docsSite{markdown: []byte("The docs couldn't be built.\n"), openAPI: []byte("{}\n"),
				page: []byte("<!DOCTYPE html><title>Docs</title><p>The docs couldn't be built.</p>\n")}
		}
		docsBuilt = d
	})
	return docsBuilt
}

func docsReplacer(cfg config) *strings.Replacer {
	base := strings.TrimRight(cfg.PublicOrigin, "/")
	if base == "" {
		base = "https://your-gateway.example"
	}
	others := ""
	for _, o := range cfg.AllowedOrigins {
		if o = strings.TrimRight(o, "/"); o != "" && o != base {
			if others != "" {
				others += ", "
			}
			others += "`" + o + "`"
		}
	}
	if others != "" {
		others = " (the same API also answers at " + others + ", an older address)"
	}
	n := func(i int) string { return strconv.Itoa(i) }
	return strings.NewReplacer(
		"%%BASE%%", base,
		"%%OTHER_ORIGINS%%", others,
		"%%VERSION%%", version,
		"%%MAX_TEXT%%", n(cfg.MaxTextLength),
		"%%GLOBAL_HOURLY%%", n(cfg.GlobalHourlyLimit),
		"%%GLOBAL_PER_RECIPIENT%%", n(cfg.GlobalPerRecipientHourly),
		"%%GLOBAL_CALLS%%", n(cfg.GlobalCallsHourly),
		"%%GLOBAL_CALLS_PER_RECIPIENT%%", n(cfg.GlobalCallsPerRecipient),
		"%%CHAT_RETENTION%%", n(cfg.ChatRetentionDays),
	)
}

func buildDocs(cfg config) (*docsSite, error) {
	r := docsReplacer(cfg)
	md := r.Replace(docsMarkdown)
	if i := strings.Index(md, "%%"); i >= 0 {
		return nil, fmt.Errorf("a placeholder isn't filled in: %q", md[i:min(len(md), i+30)])
	}
	d := &docsSite{markdown: []byte(md), openAPI: []byte(r.Replace(docsOpenAPI))}

	mdParser := goldmark.New(
		goldmark.WithExtensions(extension.GFM),
		goldmark.WithParserOptions(parser.WithAutoHeadingID()),
	)
	src := []byte(md)
	doc := mdParser.Parser().Parse(text.NewReader(src))

	// The page's contents: its title, and a link to each section.
	type navItem struct{ ID, Title string }
	var title string
	var nav []navItem
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		h, ok := n.(*ast.Heading)
		if !entering || !ok {
			return ast.WalkContinue, nil
		}
		label := headingText(h, src)
		if h.Level == 1 && title == "" {
			title = label
		}
		if h.Level == 2 {
			if id, ok := h.AttributeString("id"); ok {
				nav = append(nav, navItem{ID: string(id.([]byte)), Title: label})
			}
		}
		return ast.WalkSkipChildren, nil
	})
	var body bytes.Buffer
	if err := mdParser.Renderer().Render(&body, src, doc); err != nil {
		return nil, err
	}
	tpl, err := template.New("page").Parse(docsPageHTML)
	if err != nil {
		return nil, err
	}
	var page bytes.Buffer
	err = tpl.Execute(&page, map[string]any{
		"Title": title, "Nav": nav, "Version": version,
		"Body": template.HTML(body.String()), // goldmark escapes raw HTML in the Markdown by default
	})
	if err != nil {
		return nil, err
	}
	d.page = page.Bytes()
	return d, nil
}

func headingText(h *ast.Heading, src []byte) string {
	var b strings.Builder
	_ = ast.Walk(h, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			switch t := n.(type) {
			case *ast.Text:
				b.Write(t.Segment.Value(src))
			case *ast.CodeSpan:
				for c := t.FirstChild(); c != nil; c = c.NextSibling() {
					if tx, ok := c.(*ast.Text); ok {
						b.Write(tx.Segment.Value(src))
					}
				}
				return ast.WalkSkipChildren, nil
			}
		}
		return ast.WalkContinue, nil
	})
	return b.String()
}

func (g *gateway) docsRoutes(mux *http.ServeMux) {
	serve := func(contentType string, body func() []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			h := w.Header()
			h.Set("Content-Type", contentType)
			// no-transform: Cloudflare mustn't rewrite chat IDs (…@s.whatsapp.net) as hidden email addresses.
			h.Set("Cache-Control", "public, max-age=300, no-transform")
			// Public and without credentials: any site or tool may read it.
			h.Set("Access-Control-Allow-Origin", "*")
			h.Set("Cross-Origin-Resource-Policy", "cross-origin")
			if strings.HasPrefix(contentType, "text/html") {
				h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self' data:; "+
					"base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
			}
			_, _ = w.Write(body())
		}
	}
	mux.HandleFunc("GET /docs", serve("text/html; charset=utf-8", func() []byte { return g.docs().page }))
	mux.HandleFunc("GET /docs/{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/docs", http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /docs.md", serve("text/markdown; charset=utf-8", func() []byte { return g.docs().markdown }))
	mux.HandleFunc("GET /llms.txt", serve("text/plain; charset=utf-8", func() []byte { return g.docs().markdown }))
	mux.HandleFunc("GET /openapi.json", serve("application/json", func() []byte { return g.docs().openAPI }))
	mux.HandleFunc("GET /docs/style.css", serve("text/css; charset=utf-8", func() []byte { return docsCSS }))
	mux.HandleFunc("GET /docs/whatsapp_gateway_mcp.py", serve("text/plain; charset=utf-8", func() []byte { return docsMCPServer }))
}
