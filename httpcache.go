// Package httpcache provides a http.RoundTripper implementation that works as a
// mostly RFC-compliant cache for http responses.
//
// It is only suitable for use as a 'private' cache (i.e. for a web-browser or an API-client
// and not for a shared proxy).
package httpcache

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"
)

const (
	// XFromCache is the header added to responses that are returned from the cache
	XFromCache = "X-From-Cache"
	// XStale is the header added to responses that are stale
	XStale = "X-Stale"
	// XRevalidated is the header added to responses that got revalidated
	XRevalidated = "X-Revalidated"
)

const (
	stale = iota
	fresh
	transparent
)

// A Cache interface is used by the Transport to store and retrieve responses.
type Cache interface {
	// Get returns the []byte representation of a cached response and a bool
	// set to true if the value isn't empty
	Get(key string) (responseBytes []byte, ok bool)
	// Set stores the []byte representation of a response against a key
	Set(key string, responseBytes []byte)
	// Delete removes the value associated with the key
	Delete(key string)
}

// cacheKey returns the cache key for req.
func cacheKey(req *http.Request) string {
	if req.Method == http.MethodGet {
		return req.URL.String()
	} else {
		return req.Method + " " + req.URL.String()
	}
}

// CachedResponse returns the cached http.Response for req if present, and nil
// otherwise.
func CachedResponse(c Cache, req *http.Request) (resp *http.Response, err error) {
	cachedVal, ok := c.Get(cacheKey(req))
	if !ok {
		return
	}

	b := bytes.NewBuffer(cachedVal)
	return http.ReadResponse(bufio.NewReader(b), req)
}

// MemoryCache is an implementation of Cache that stores responses in an in-memory map.
type MemoryCache struct {
	mu    sync.RWMutex
	items map[string][]byte
}

// Get returns the []byte representation of the response and true if present, false if not
func (c *MemoryCache) Get(key string) (resp []byte, ok bool) {
	c.mu.RLock()
	resp, ok = c.items[key]
	c.mu.RUnlock()
	return resp, ok
}

// Set saves response resp to the cache with key
func (c *MemoryCache) Set(key string, resp []byte) {
	c.mu.Lock()
	c.items[key] = resp
	c.mu.Unlock()
}

// Delete removes key from the cache
func (c *MemoryCache) Delete(key string) {
	c.mu.Lock()
	delete(c.items, key)
	c.mu.Unlock()
}

// NewMemoryCache returns a new Cache that will store items in an in-memory map
func NewMemoryCache() *MemoryCache {
	c := &MemoryCache{items: map[string][]byte{}}
	return c
}

// Transport is an implementation of http.RoundTripper that will return values from a cache
// where possible (avoiding a network request) and will additionally add validators (etag/if-modified-since)
// to repeated requests allowing servers to return 304 / Not Modified
type Transport struct {
	// The RoundTripper interface actually used to make requests
	// If nil, http.DefaultTransport is used
	Transport http.RoundTripper
	Cache     Cache
	// If true, responses returned from the cache will be given an extra header, X-From-Cache
	MarkCachedResponses bool
}

// NewTransport returns a new Transport with the
// provided Cache implementation and MarkCachedResponses set to true
func NewTransport(c Cache) *Transport {
	return &Transport{Cache: c, MarkCachedResponses: true}
}

// Client returns an *http.Client that caches responses.
func (t *Transport) Client() *http.Client {
	return &http.Client{Transport: t}
}

// varyMatches will return false unless all of the cached values for the headers listed in Vary
// match the new request
func varyMatches(cachedResp *http.Response, req *http.Request) bool {
	for _, header := range headerAllCommaSepValues(cachedResp.Header, "vary") {
		header = http.CanonicalHeaderKey(header)
		if header == "*" {
			return false
		}
		if header != "" && req.Header.Get(header) != cachedResp.Header.Get("X-Varied-"+header) {
			return false
		}
	}
	return true
}

// RoundTrip takes a Request and returns a Response
//
// If there is a fresh Response already in cache, then it will be returned without connecting to
// the server.
//
// If there is a stale Response, then any validators it contains will be set on the new request
// to give the server a chance to respond with NotModified. If this happens, then the cached Response
// will be returned.
func (t *Transport) RoundTrip(req *http.Request) (resp *http.Response, err error) {
	cacheKey := cacheKey(req)
	cacheable := (req.Method == "GET" || req.Method == "HEAD") && req.Header.Get("range") == ""
	reqCacheControl := parseCacheControl(req.Header)
	var cachedResp *http.Response
	if cacheable {
		cachedResp, err = CachedResponse(t.Cache, req)
	} else if m := req.Method; m != http.MethodGet && m != http.MethodHead && m != http.MethodOptions && m != http.MethodTrace {
		// An unsafe method invalidates stored responses for the target URI
		// (RFC 9111 section 4.4); only GET and HEAD responses are ever stored.
		// Done up front, whatever the outcome: a spurious miss beats stale data.
		t.Cache.Delete(req.URL.String())
		t.Cache.Delete(http.MethodHead + " " + req.URL.String())
	}
	// A cached entry for another variant, a cached server error, or a 304
	// stored by an older version must never be served, not even via
	// revalidation or stale-if-error.
	if cachedResp != nil && err == nil && (!varyMatches(cachedResp, req) ||
		cachedResp.StatusCode >= http.StatusInternalServerError || cachedResp.StatusCode == http.StatusNotModified) {
		_ = drainBody(cachedResp.Body)
		cachedResp = nil
	}

	transport := t.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}

	if cacheable && cachedResp != nil && err == nil {
		if t.MarkCachedResponses {
			cachedResp.Header.Set(XFromCache, "1")
		}

		freshness := getFreshness(cachedResp.Header, req.Header)
		if freshness == fresh {
			return cachedResp, nil
		}

		// A 304 is answered with the cached body, which is only right when the
		// 304 answers the cache's own validators, not ones the caller set.
		validating := false
		if freshness == stale {
			// Validate the cached copy; its validators replace all of the
			// caller's, since a leftover If-None-Match would take precedence.
			etag := cachedResp.Header.Get("etag")
			lastModified := cachedResp.Header.Get("last-modified")
			if etag != "" || lastModified != "" {
				req = cloneRequest(req)
				req.Header.Del("if-none-match")
				req.Header.Del("if-modified-since")
				if etag != "" {
					req.Header.Set("if-none-match", etag)
				}
				if lastModified != "" {
					req.Header.Set("if-modified-since", lastModified)
				}
				validating = true
			}
		}

		if _, ok := reqCacheControl["only-if-cached"]; ok {
			// The cached entry can't be used as-is and only-if-cached forbids
			// contacting the network (RFC 9111 section 5.2.1.7).
			_ = drainBody(cachedResp.Body)
			return newGatewayTimeoutResponse(req), nil
		}

		resp, err = transport.RoundTrip(req)
		if err == nil && resp.StatusCode == http.StatusNotModified && validating {
			// Replace the 304 response with the one from cache, but update with some new headers
			endToEndHeaders := getEndToEndHeaders(resp.Header)
			for _, header := range endToEndHeaders {
				cachedResp.Header[header] = resp.Header[header]
			}
			if t.MarkCachedResponses {
				cachedResp.Header[XRevalidated] = []string{"1"}
			}
			if resp != nil {
				_ = drainBody(resp.Body)
			}
			resp = cachedResp
		} else if (err != nil || resp.StatusCode >= 500) && canStaleOnError(cachedResp.Header, req.Header) {
			// In case of transport failure and stale-if-error activated, returns cached content
			// when available
			if resp != nil {
				_ = drainBody(resp.Body)
			}
			if t.MarkCachedResponses {
				cachedResp.Header[XStale] = []string{"1"}
			}
			return cachedResp, nil
		} else {
			if err != nil || (resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotModified) {
				t.Cache.Delete(cacheKey)
			}
			if err != nil {
				return nil, err
			}
		}
	} else {
		if _, ok := reqCacheControl["only-if-cached"]; ok {
			// Don't fall through to the store block: the synthetic 504
			// must not be written to the cache.
			return newGatewayTimeoutResponse(req), nil
		}
		resp, err = transport.RoundTrip(req)
		if err != nil {
			return nil, err
		}
	}

	// A 304 that reaches here answers the caller's own validators: it isn't a
	// full response to store, and says nothing about the stored entry.
	if resp.StatusCode == http.StatusNotModified {
		return resp, nil
	}
	if cacheable && canStore(reqCacheControl, parseCacheControl(resp.Header)) {
		for _, varyKey := range headerAllCommaSepValues(resp.Header, "vary") {
			varyKey = http.CanonicalHeaderKey(varyKey)
			fakeHeader := "X-Varied-" + varyKey
			reqValue := req.Header.Get(varyKey)
			if reqValue != "" {
				resp.Header.Set(fakeHeader, reqValue)
			}
		}
		switch req.Method {
		case "GET":
			// Delay caching until EOF is reached.
			resp.Body = &cachingReadCloser{
				R: resp.Body,
				OnEOF: func(r io.Reader) {
					resp := *resp
					resp.Body = io.NopCloser(r)
					respBytes, err := dumpResponseForStore(&resp)
					if err == nil {
						t.Cache.Set(cacheKey, respBytes)
					}
				},
			}
		default:
			respBytes, err := dumpResponseForStore(resp)
			if err == nil {
				t.Cache.Set(cacheKey, respBytes)
			}
		}
	} else {
		t.Cache.Delete(cacheKey)
	}
	return resp, nil
}

// ErrNoDateHeader indicates that the HTTP headers contained no Date header.
var ErrNoDateHeader = errors.New("no Date header")

// Date parses and returns the value of the Date header.
func Date(respHeaders http.Header) (date time.Time, err error) {
	dateHeader := respHeaders.Get("date")
	if dateHeader == "" {
		err = ErrNoDateHeader
		return
	}

	return parseHTTPDate(dateHeader)
}

// parseHTTPDate parses an HTTP date in any of the three formats allowed by
// RFC 9110 (via http.ParseTime), falling back to RFC 1123 with a non-GMT zone.
func parseHTTPDate(s string) (time.Time, error) {
	if t, err := http.ParseTime(s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC1123, s)
}

type realClock struct{}

func (c *realClock) since(d time.Time) time.Duration {
	return time.Since(d)
}

type timer interface {
	since(d time.Time) time.Duration
}

var clock timer = &realClock{}

// getFreshness will return one of fresh/stale/transparent based on the cache-control
// values of the request and the response
//
// fresh indicates the response can be returned
// stale indicates that the response needs validating before it is returned
// transparent indicates the response should not be used to fulfil the request
//
// Because this is only a private cache, 'public' and 'private' in cache-control aren't
// significant. Similarly, smax-age isn't used.
func getFreshness(respHeaders, reqHeaders http.Header) (freshness int) {
	respCacheControl := parseCacheControl(respHeaders)
	reqCacheControl := parseCacheControl(reqHeaders)
	if _, ok := reqCacheControl["no-cache"]; ok {
		return transparent
	}
	if _, ok := respCacheControl["no-cache"]; ok {
		return stale
	}
	date, err := Date(respHeaders)
	if err != nil {
		return stale
	}
	currentAge := responseAge(respHeaders, date)
	lifetime, hasExplicitLifetime := respLifetime(respHeaders, respCacheControl, date)

	if maxAge, ok := reqCacheControl["max-age"]; ok {
		// the client is willing to accept a response whose age is no greater than the
		// specified time in seconds; it can only tighten an explicit lifetime, but is
		// used as the heuristic lifetime (RFC 9111 section 4.2.2) for a response with
		// no expiration information — a deliberate policy for this private cache
		reqLifetime, err := time.ParseDuration(maxAge + "s")
		if err != nil {
			reqLifetime = 0
		}
		if !hasExplicitLifetime || reqLifetime < lifetime {
			lifetime = reqLifetime
		}
	}
	if minfresh, ok := reqCacheControl["min-fresh"]; ok {
		//  the client wants a response that will still be fresh for at least the specified number of seconds.
		minfreshDuration, err := time.ParseDuration(minfresh + "s")
		if err == nil {
			currentAge = time.Duration(currentAge + minfreshDuration)
		}
	}

	// A response with must-revalidate can never be served stale, so max-stale
	// doesn't apply to it (RFC 9111 section 5.2.2.2); a still-fresh response
	// falls through to the normal freshness check.
	_, mustRevalidate := respCacheControl["must-revalidate"]
	if maxstale, ok := reqCacheControl["max-stale"]; ok && !mustRevalidate {
		// Indicates that the client is willing to accept a response that has exceeded its expiration time.
		// If max-stale is assigned a value, then the client is willing to accept a response that has exceeded
		// its expiration time by no more than the specified number of seconds.
		// If no value is assigned to max-stale, then the client is willing to accept a stale response of any age.
		//
		// Responses served only because of a max-stale value are supposed to have a Warning header added to them,
		// but that seems like a  hassle, and is it actually useful? If so, then there needs to be a different
		// return-value available here.
		if maxstale == "" {
			return fresh
		}
		maxstaleDuration, err := time.ParseDuration(maxstale + "s")
		if err == nil {
			currentAge = time.Duration(currentAge - maxstaleDuration)
		}
	}

	if lifetime > currentAge {
		return fresh
	}

	return stale
}

// responseAge returns the response's current age. The cache doesn't store the
// response receipt time, so max(now-Date, Age) is the tightest available lower
// bound on the RFC 9111 section 4.2.3 current age; it under-counts only when
// the origin's Date is skewed.
func responseAge(respHeaders http.Header, date time.Time) time.Duration {
	age := clock.since(date)
	if ageHeader := respHeaders.Get("Age"); ageHeader != "" {
		if v, err := time.ParseDuration(ageHeader + "s"); err == nil && v > age {
			age = v
		}
	}
	return age
}

// respLifetime returns the response's explicit freshness lifetime and whether
// the response carries any expiration information (max-age or Expires). If a
// response includes both an Expires header and a max-age directive, the
// max-age directive overrides the Expires header, even if the Expires header
// is more restrictive.
func respLifetime(respHeaders http.Header, respCacheControl cacheControl, date time.Time) (time.Duration, bool) {
	if maxAge, ok := respCacheControl["max-age"]; ok {
		lifetime, err := time.ParseDuration(maxAge + "s")
		if err != nil {
			return 0, true
		}
		return lifetime, true
	}
	if expiresHeader := respHeaders.Get("Expires"); expiresHeader != "" {
		expires, err := parseHTTPDate(expiresHeader)
		if err != nil {
			return 0, true
		}
		return expires.Sub(date), true
	}
	return 0, false
}

// Returns true if either the request or the response includes the stale-if-error
// cache control extension: https://tools.ietf.org/html/rfc5861
func canStaleOnError(respHeaders, reqHeaders http.Header) bool {
	respCacheControl := parseCacheControl(respHeaders)
	reqCacheControl := parseCacheControl(reqHeaders)

	// stale-if-error doesn't override must-revalidate (RFC 5861 section 4).
	if _, ok := respCacheControl["must-revalidate"]; ok {
		return false
	}

	var err error
	staleWindow := time.Duration(-1)

	if staleMaxAge, ok := respCacheControl["stale-if-error"]; ok {
		if staleMaxAge != "" {
			staleWindow, err = time.ParseDuration(staleMaxAge + "s")
			if err != nil {
				return false
			}
		} else {
			return true
		}
	}
	if staleMaxAge, ok := reqCacheControl["stale-if-error"]; ok {
		if staleMaxAge != "" {
			staleWindow, err = time.ParseDuration(staleMaxAge + "s")
			if err != nil {
				return false
			}
		} else {
			return true
		}
	}

	if staleWindow >= 0 {
		date, err := Date(respHeaders)
		if err != nil {
			return false
		}
		// The window starts when the response becomes stale (RFC 5861):
		// freshness lifetime plus the stale-if-error value.
		lifetime, _ := respLifetime(respHeaders, respCacheControl, date)
		if lifetime+staleWindow > responseAge(respHeaders, date) {
			return true
		}
	}

	return false
}

func getEndToEndHeaders(respHeaders http.Header) []string {
	// These headers are always hop-by-hop
	hopByHopHeaders := map[string]struct{}{
		"Connection":          {},
		"Keep-Alive":          {},
		"Proxy-Authenticate":  {},
		"Proxy-Authorization": {},
		"Te":                  {},
		"Trailers":            {},
		"Transfer-Encoding":   {},
		"Upgrade":             {},
	}

	for extra := range strings.SplitSeq(respHeaders.Get("connection"), ",") {
		// any header listed in connection, if present, is also considered hop-by-hop
		if strings.Trim(extra, " ") != "" {
			hopByHopHeaders[http.CanonicalHeaderKey(extra)] = struct{}{}
		}
	}
	endToEndHeaders := []string{}
	for respHeader := range respHeaders {
		if _, ok := hopByHopHeaders[respHeader]; !ok {
			endToEndHeaders = append(endToEndHeaders, respHeader)
		}
	}
	return endToEndHeaders
}

func canStore(reqCacheControl, respCacheControl cacheControl) (canStore bool) {
	if _, ok := respCacheControl["no-store"]; ok {
		return false
	}
	if _, ok := reqCacheControl["no-store"]; ok {
		return false
	}
	return true
}

// dumpResponseForStore serializes resp for storage, without the marker
// headers (X-From-Cache etc.) that are meant for the caller only. Like
// httputil.DumpResponse, it consumes resp.Body and replaces it with a
// fresh reader over the same bytes.
func dumpResponseForStore(resp *http.Response) ([]byte, error) {
	stripped := *resp
	stripped.Header = resp.Header.Clone()
	stripped.Header.Del(XFromCache)
	stripped.Header.Del(XStale)
	stripped.Header.Del(XRevalidated)
	b, err := httputil.DumpResponse(&stripped, true)
	resp.Body = stripped.Body
	return b, err
}

func newGatewayTimeoutResponse(req *http.Request) *http.Response {
	var braw bytes.Buffer
	braw.WriteString("HTTP/1.1 504 Gateway Timeout\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(&braw), req)
	if err != nil {
		panic(err)
	}
	return resp
}

// cloneRequest returns a clone of the provided *http.Request.
// The clone is a shallow copy of the struct and its Header map.
// (This function copyright goauth2 authors: https://code.google.com/p/goauth2)
func cloneRequest(r *http.Request) *http.Request {
	// shallow copy of the struct
	r2 := new(http.Request)
	*r2 = *r
	// deep copy of the Header
	r2.Header = make(http.Header)
	maps.Copy(r2.Header, r.Header)
	return r2
}

type cacheControl map[string]string

func parseCacheControl(headers http.Header) cacheControl {
	cc := cacheControl{}
	// directives may be spread across multiple Cache-Control field lines
	// (RFC 9110 section 5.3)
	ccHeader := strings.Join(headers.Values("Cache-Control"), ",")
	for _, part := range splitQuoted(ccHeader, ',') {
		part = strings.Trim(part, " ")
		if part == "" {
			continue
		}
		if strings.ContainsRune(part, '=') {
			keyval := strings.SplitN(part, "=", 2)
			// directive names are case-insensitive (RFC 9111 section 5.2) and
			// values may use the quoted-string form; malformed values (half
			// quoted or empty quoted) are kept verbatim so they fail parsing
			// instead of silently becoming valid
			val := strings.Trim(keyval[1], " ")
			if len(val) >= 2 && strings.HasPrefix(val, `"`) && strings.HasSuffix(val, `"`) {
				if unquoted := val[1 : len(val)-1]; unquoted != "" {
					val = unquoted
				}
			}
			cc[strings.ToLower(strings.Trim(keyval[0], " "))] = val
		} else {
			cc[strings.ToLower(part)] = ""
		}
	}
	return cc
}

// splitQuoted splits s on sep, ignoring separators inside double-quoted
// strings. Quoted-pair escapes aren't handled; they don't occur in
// Cache-Control values in practice.
func splitQuoted(s string, sep rune) []string {
	var parts []string
	var inQuotes bool
	last := 0
	for i, r := range s {
		switch {
		case r == '"':
			inQuotes = !inQuotes
		case r == sep && !inQuotes:
			parts = append(parts, s[last:i])
			last = i + 1
		}
	}
	if inQuotes {
		// An unbalanced quote would swallow every later directive; fail safe
		// by splitting on every separator so directives like no-store aren't
		// lost to a malformed value.
		return strings.Split(s, string(sep))
	}
	return append(parts, s[last:])
}

// headerAllCommaSepValues returns all comma-separated values (each
// with whitespace trimmed) for header name in headers. According to
// Section 4.2 of the HTTP/1.1 spec
// (http://www.w3.org/Protocols/rfc2616/rfc2616-sec4.html#sec4.2),
// values from multiple occurrences of a header should be concatenated, if
// the header's value is a comma-separated list.
func headerAllCommaSepValues(headers http.Header, name string) []string {
	var vals []string
	for _, val := range headers[http.CanonicalHeaderKey(name)] {
		fields := strings.Split(val, ",")
		for i, f := range fields {
			fields[i] = strings.TrimSpace(f)
		}
		vals = append(vals, fields...)
	}
	return vals
}

// cachingReadCloser is a wrapper around ReadCloser R that calls OnEOF
// handler with a full copy of the content read from R when EOF is
// reached.
type cachingReadCloser struct {
	// Underlying ReadCloser.
	R io.ReadCloser
	// OnEOF is called with a copy of the content of R when EOF is reached.
	OnEOF func(io.Reader)

	buf         bytes.Buffer // buf stores a copy of the content of R.
	eofOnce     sync.Once
	readStarted bool
}

// Read reads the next len(p) bytes from R or until R is drained. The
// return value n is the number of bytes read. If R has no data to
// return, err is io.EOF and OnEOF is called with a full copy of what
// has been read so far.
func (r *cachingReadCloser) Read(p []byte) (n int, err error) {
	n, err = r.R.Read(p)
	r.readStarted = true
	r.buf.Write(p[:n])
	if err == io.EOF {
		r.eofOnce.Do(func() {
			r.OnEOF(bytes.NewReader(r.buf.Bytes()))
		})
	}
	return n, err
}

func (r *cachingReadCloser) Close() error {
	if r.readStarted {
		r.eofOnce.Do(func() {
			const maxDrain = 1024 * 1024
			n, err := io.Copy(&r.buf, io.LimitReader(r.R, maxDrain))
			if err == nil && n < maxDrain {
				r.OnEOF(bytes.NewReader(r.buf.Bytes()))
			}
		})
	}
	return r.R.Close()
}

// NewMemoryCacheTransport returns a new Transport using the in-memory cache implementation
func NewMemoryCacheTransport() *Transport {
	c := NewMemoryCache()
	t := NewTransport(c)
	return t
}

const drainSize = 32 * 1024

func drainBody(body io.ReadCloser) (err error) {
	if body == nil {
		return
	}
	defer func() { err = body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(body, drainSize))
	return
}
