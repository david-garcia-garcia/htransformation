package htransformation_test

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
	"time"

	plug "github.com/tomMoulard/htransformation"
	"github.com/tomMoulard/htransformation/pkg/tests/assert"
	"github.com/tomMoulard/htransformation/pkg/tests/require"
	"github.com/tomMoulard/htransformation/pkg/types"
)

// writerOnly hides every optional interface of the response writer.
// Traefik does the same to the plugin, because of Yaegi.
type writerOnly struct {
	http.ResponseWriter
}

// TestStreaming checks that the client gets each part of a streamed response
// while the upstream is still sending.
func TestStreaming(t *testing.T) {
	t.Parallel()

	const event = "data: 1\n"

	testCases := []struct {
		name        string
		contentType string
		hideFlush   bool
	}{
		{name: "server-sent events", contentType: "text/event-stream"},
		{name: "server-sent events without Flush", contentType: "text/event-stream", hideFlush: true},
		{name: "unknown length without Flush", contentType: "text/plain", hideFlush: true},
	}

	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			release := make(chan struct{})

			upstream := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
				rw.Header().Set("Content-Type", test.contentType)
				rw.Header().Set("X-Secret", "value")

				_, _ = io.WriteString(rw, event)
				_ = http.NewResponseController(rw).Flush()

				<-release
			}))
			t.Cleanup(upstream.Close)

			upstreamURL, err := url.Parse(upstream.URL)
			require.NoError(t, err)

			proxy := httputil.NewSingleHostReverseProxy(upstreamURL)
			next := http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
				if test.hideFlush {
					rw = writerOnly{rw}
				}

				proxy.ServeHTTP(rw, req)
			})

			cfg := plug.CreateConfig()
			cfg.Rules = []types.Rule{{Name: "delete", Header: "X-Secret", Type: types.Delete, SetOnResponse: true}}

			handler, err := plug.New(t.Context(), next, cfg, "streaming")
			require.NoError(t, err)

			front := httptest.NewServer(handler)
			t.Cleanup(front.Close)

			// Runs before the servers close, so the upstream never blocks them.
			t.Cleanup(func() { close(release) })

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, front.URL, nil)
			require.NoError(t, err)

			client := &http.Client{Timeout: 5 * time.Second}

			resp, err := client.Do(req)
			require.NoError(t, err)

			defer func() { _ = resp.Body.Close() }()

			line, err := bufio.NewReader(resp.Body).ReadString('\n')
			require.NoError(t, err)

			assert.Equal(t, event, line)
			assert.Equal(t, "", resp.Header.Get("X-Secret"))
		})
	}
}
