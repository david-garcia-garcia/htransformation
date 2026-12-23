package htransformation_test

import (
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/http/httputil"
	"net/textproto"
	"net/url"
	"testing"

	plug "github.com/tomMoulard/htransformation"
	"github.com/tomMoulard/htransformation/pkg/tests/assert"
	"github.com/tomMoulard/htransformation/pkg/tests/require"
	"github.com/tomMoulard/htransformation/pkg/types"
)

// TestSetOnResponseEarlyHints checks that the response rules apply to the
// final response when an informational response comes first.
func TestSetOnResponseEarlyHints(t *testing.T) {
	t.Parallel()

	backend := http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Link", "</style.css>")
		rw.Header().Set("X-Secret", "hint")
		rw.WriteHeader(http.StatusEarlyHints)

		rw.Header().Set("X-Secret", "final")
		rw.WriteHeader(http.StatusNotFound)
	})

	upstream := httptest.NewServer(backend)
	t.Cleanup(upstream.Close)

	upstreamURL, err := url.Parse(upstream.URL)
	require.NoError(t, err)

	testCases := []struct {
		name string
		next http.Handler
	}{
		{name: "reverse proxy", next: httputil.NewSingleHostReverseProxy(upstreamURL)},
		{name: "handler that keeps its headers", next: backend},
	}

	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cfg := plug.CreateConfig()
			cfg.Rules = []types.Rule{
				{Name: "delete", Header: "X-Secret", Type: types.Delete, SetOnResponse: true},
				{Name: "join", Header: "Link", Sep: ",", Values: []string{"</app.js>"}, Type: types.Join, SetOnResponse: true},
			}

			handler, err := plug.New(t.Context(), test.next, cfg, "early-hints")
			require.NoError(t, err)

			front := httptest.NewServer(handler)
			t.Cleanup(front.Close)

			var hints []http.Header

			ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
				Got1xxResponse: func(_ int, header textproto.MIMEHeader) error {
					hints = append(hints, http.Header(header))

					return nil
				},
			})

			req, err := http.NewRequestWithContext(ctx, http.MethodGet, front.URL, nil)
			require.NoError(t, err)

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())

			assert.Equal(t, http.StatusNotFound, resp.StatusCode)
			assert.Equal(t, "", resp.Header.Get("X-Secret"))
			assert.Equal(t, "</style.css>,</app.js>", resp.Header.Get("Link"))

			if assert.Equal(t, 1, len(hints)) {
				assert.Equal(t, "", hints[0].Get("X-Secret"))
				assert.Equal(t, "</style.css>,</app.js>", hints[0].Get("Link"))
			}
		})
	}
}
