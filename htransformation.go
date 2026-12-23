package htransformation

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/tomMoulard/htransformation/pkg/handler/casing"
	"github.com/tomMoulard/htransformation/pkg/handler/copier"
	"github.com/tomMoulard/htransformation/pkg/handler/deleter"
	"github.com/tomMoulard/htransformation/pkg/handler/join"
	"github.com/tomMoulard/htransformation/pkg/handler/rename"
	"github.com/tomMoulard/htransformation/pkg/handler/rewrite"
	"github.com/tomMoulard/htransformation/pkg/handler/set"
	"github.com/tomMoulard/htransformation/pkg/types"
)

// HeadersTransformation holds the necessary components of a Traefik plugin.
type HeadersTransformation struct {
	name         string
	next         http.Handler
	reqHandlers  []types.Handler
	respHandlers []types.Handler
}

// Config holds configuration to be passed to the plugin.
type Config struct {
	Rules []types.Rule
}

// CreateConfig populates the Config data object.
func CreateConfig() *Config {
	return &Config{
		Rules: []types.Rule{},
	}
}

// New instantiates and returns the required components used to handle an HTTP request.
func New(_ context.Context, next http.Handler, config *Config, name string) (http.Handler, error) {
	handlerBuilder := map[types.RuleType]func(types.Rule) (types.Handler, error){
		types.Case:              casing.New,
		types.Delete:            deleter.New,
		types.Join:              join.New,
		types.Rename:            rename.New,
		types.ResponseToRequest: copier.New,
		types.RewriteValueRule:  rewrite.New,
		types.Set:               set.New,
	}

	reqHandlers := make([]types.Handler, 0, len(config.Rules))
	respHandlers := make([]types.Handler, 0, len(config.Rules))

	for index, rule := range config.Rules {
		// ResponseToRequest works on both sides: it cleans the request, then copies from the response.
		if rule.Type == types.ResponseToRequest {
			rule.SetOnResponse = true

			if !rule.KeepOnRequest {
				cleaner, err := copier.NewCleaner(rule)
				if err != nil {
					return nil, fmt.Errorf("%w: %s", err, rule.Name)
				}

				reqHandlers = append(reqHandlers, cleaner)
			}
		}

		newHandler, ok := handlerBuilder[rule.Type]
		if !ok {
			return nil, invalidRuleTypeError(index, rule)
		}

		handler, err := newHandler(rule)
		if err != nil {
			return nil, fmt.Errorf("%w: %s", err, rule.Name)
		}

		err = handler.Validate()
		if err != nil {
			return nil, fmt.Errorf("%w: %s", err, rule.Name)
		}

		if rule.SetOnResponse {
			respHandlers = append(respHandlers, handler)
		} else {
			reqHandlers = append(reqHandlers, handler)
		}
	}

	return &HeadersTransformation{
		name:         name,
		next:         next,
		reqHandlers:  reqHandlers,
		respHandlers: respHandlers,
	}, nil
}

// invalidRuleTypeError explains why a rule has no known type.
// An empty Type usually means the rule fields sit under a "Rule:" key (issue #107).
func invalidRuleTypeError(index int, rule types.Rule) error {
	if rule.Type == "" {
		return fmt.Errorf(
			"%w: rule %d (%q) has no Type: "+
				"put Name, Header, Type and the other fields directly in each item of Rules, not under a %q key",
			types.ErrInvalidRuleType, index, rule.Name, "Rule:")
	}

	return fmt.Errorf("%w: rule %d (%q) has Type %q: use one of %s, %s, %s, %s, %s, %s",
		types.ErrInvalidRuleType, index, rule.Name, rule.Type,
		types.Delete, types.Join, types.Rename, types.ResponseToRequest, types.RewriteValueRule, types.Set)
}

// ServeHTTP iterates over every header to match the ones specified in the config and
// returns nothing if regexp failed.
func (u *HeadersTransformation) ServeHTTP(responseWriter http.ResponseWriter, request *http.Request) {
	for _, handler := range u.reqHandlers {
		handler.Handle(responseWriter, request)
	}

	wrappedResponseWriter := newWrappedResponseWriter(responseWriter, func(rw http.ResponseWriter) {
		for _, handler := range u.respHandlers {
			handler.Handle(rw, request)
		}
	})

	u.next.ServeHTTP(wrappedResponseWriter, request)

	// The next handler can return without a call to Write or WriteHeader.
	// net/http then sends the header itself, so the response rules must run now.
	wrappedResponseWriter.handleResponseHeader()
}

type wrappedResponseWriter struct {
	rw         http.ResponseWriter
	handler    func(http.ResponseWriter)
	headerSent bool
}

func newWrappedResponseWriter(rw http.ResponseWriter, handler func(http.ResponseWriter)) *wrappedResponseWriter {
	return &wrappedResponseWriter{
		rw:         rw,
		handler:    handler,
		headerSent: false,
	}
}

func (wrw *wrappedResponseWriter) Header() http.Header {
	return wrw.rw.Header()
}

func (wrw *wrappedResponseWriter) Write(p []byte) (int, error) {
	wrw.handleResponseHeader()

	written, err := wrw.rw.Write(p)
	if err != nil {
		return 0, fmt.Errorf("write response: %w", err)
	}

	if wrw.isStreaming() {
		wrw.Flush()
	}

	return written, nil
}

// Flush sends the buffered data to the client. It also sends the response
// header, so the response rules must run first.
func (wrw *wrappedResponseWriter) Flush() {
	flusher, ok := wrw.rw.(http.Flusher)
	if !ok {
		return
	}

	wrw.handleResponseHeader()
	flusher.Flush()
}

func (wrw *wrappedResponseWriter) WriteHeader(statusCode int) {
	// 101 Switching Protocols is the only 1xx status that ends the response header.
	if statusCode >= http.StatusContinue && statusCode < http.StatusOK && statusCode != http.StatusSwitchingProtocols {
		wrw.writeInformationalHeader(statusCode)

		return
	}

	wrw.handleResponseHeader()
	wrw.rw.WriteHeader(statusCode)
}

func (wrw *wrappedResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := wrw.rw.(http.Hijacker)
	if !ok {
		return nil, nil, types.ErrNotHTTPHijacker
	}

	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return nil, nil, fmt.Errorf("hijack: %w", err)
	}

	return conn, rw, nil
}

// writeInformationalHeader sends a 1xx response, such as 103 Early Hints.
// The final response is still to come and needs the rules too, so this restores
// the headers: a Join rule, for example, must not apply twice to the same value.
func (wrw *wrappedResponseWriter) writeInformationalHeader(statusCode int) {
	headers := wrw.rw.Header()
	original := headers.Clone()

	if !wrw.headerSent {
		wrw.handler(wrw.rw)
	}

	wrw.rw.WriteHeader(statusCode)

	for name := range headers {
		delete(headers, name)
	}

	for name, values := range original {
		headers[name] = values //nolint:modernize // Yaegi cannot run maps.Copy.
	}
}

func (wrw *wrappedResponseWriter) handleResponseHeader() {
	if wrw.headerSent {
		return
	}

	wrw.headerSent = true
	wrw.handler(wrw.rw)
}

// isStreaming tells if the response must reach the client as it is written.
// Traefik runs the plugin with Yaegi, which hides Flush from the reverse proxy.
// Thus, Write flushes in the same cases as httputil.ReverseProxy does:
// server-sent events, and responses of unknown length.
func (wrw *wrappedResponseWriter) isStreaming() bool {
	headers := wrw.rw.Header()

	return headers.Get("Content-Length") == "" || strings.HasPrefix(headers.Get("Content-Type"), "text/event-stream")
}
