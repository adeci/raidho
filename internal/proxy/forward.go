package proxy

import (
	"bytes"
	"io"
	"net/http"
	"slices"
	"strings"
)

var hopByHop = []string{
	"Connection", "Keep-Alive", "Proxy-Connection", "Proxy-Authenticate", "Proxy-Authorization",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// forwardHeaders drops client credentials, cookies and accept-encoding.
// X-Forwarded-*, Forwarded and X-Real-Ip go too: they describe the hop
// through the reverse proxy, not the client's request.
func forwardHeaders(in http.Header) http.Header {
	out := in.Clone()
	for _, v := range in.Values("Connection") {
		for name := range strings.SplitSeq(v, ",") {
			if name = strings.TrimSpace(name); name != "" {
				out.Del(name)
			}
		}
	}
	for _, name := range hopByHop {
		out.Del(name)
	}
	for _, name := range []string{"Authorization", "X-Api-Key", "Cookie", "Accept-Encoding", "Forwarded", "X-Real-Ip", "Content-Length", "Host"} {
		out.Del(name)
	}
	for name := range out {
		if strings.HasPrefix(name, "X-Forwarded-") {
			delete(out, name)
		}
	}
	return out
}

// Content-Length is dropped so net/http manages response framing (computing it
// for small buffered bodies and using chunked encoding for streams and large
// bodies). X-Raidho-Request-Id and X-Raidho-Scrubbed are skipped so an upstream
// cannot overwrite or spoof router headers.
func copyResponseHeaders(dst, src http.Header) {
	skip := []string{"Set-Cookie", "Content-Length", "X-Raidho-Request-Id", "X-Raidho-Scrubbed"}
	for _, v := range src.Values("Connection") {
		for name := range strings.SplitSeq(v, ",") {
			if name = strings.TrimSpace(name); name != "" {
				skip = append(skip, http.CanonicalHeaderKey(name))
			}
		}
	}
	for name, values := range src {
		if slices.Contains(hopByHop, name) || slices.Contains(skip, name) {
			continue
		}
		dst[name] = slices.Clone(values)
	}
}

// response is a failed upstream response kept in case every account fails.
type response struct {
	status int
	header http.Header
	body   []byte
}

func (r *response) write(w http.ResponseWriter) {
	writeUpstream(w, r.status, r.header, bytes.NewReader(r.body))
}

func writeUpstream(w http.ResponseWriter, status int, header http.Header, body io.Reader) {
	copyResponseHeaders(w.Header(), header)
	w.WriteHeader(status)
	io.Copy(w, body)
}
