package inertia_test

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/gocopper/copper/chttp"
	"github.com/gocopper/copper/clogger"
	"github.com/gocopper/pkg/inertia"
)

func TestRenderer_Render_Vary(t *testing.T) {
	t.Parallel()

	html, err := chttp.NewHTMLRenderer(chttp.NewHTMLRendererParams{
		HTMLDir: fstest.MapFS{
			"src/layouts/main.html":          {Data: []byte(`{{ template "content" . }}`)},
			"src/pages/react-inertia.gohtml": {Data: []byte(`{{ define "content" }}page{{ end }}`)},
		},
		Logger: clogger.NewNoop(),
	})
	if err != nil {
		t.Fatal(err)
	}

	renderer := inertia.NewRenderer(inertia.NewRendererParams{
		HTMLReaderWriter: chttp.NewHTMLReaderWriter(html, chttp.Config{}, clogger.NewNoop()),
		JSONReaderWriter: chttp.NewJSONReaderWriter(chttp.Config{}, clogger.NewNoop()),
		Logger:           clogger.NewNoop(),
	})

	for _, inertiaHeader := range []string{"", "true"} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("x-inertia", inertiaHeader)

		w := httptest.NewRecorder()
		w.Header().Set("Vary", "Accept-Encoding")

		renderer.Render(w, req, inertia.RenderParams{Component: "index"})

		if w.Code != http.StatusOK {
			t.Errorf("x-inertia %q: status = %d", inertiaHeader, w.Code)
		}

		want := []string{"Accept-Encoding", "X-Inertia"}
		if got := w.Result().Header.Values("Vary"); !slices.Equal(got, want) {
			t.Errorf("x-inertia %q: Vary = %q, want %q", inertiaHeader, got, want)
		}
	}
}
