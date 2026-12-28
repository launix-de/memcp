/*
Copyright (C) 2023-2026  Carl-Philip Hänsch

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU General Public License for more details.

	You should have received a copy of the GNU General Public License
	along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/
package scm

import "io"
import "fmt"
import "net"
import "time"
import "mime"
import "sync"
import "context"
import "strings"
import "strconv"
import "net/url"
import "net/http"
import "net/http/httputil"
import "sync/atomic"
import "encoding/json"
import "unicode/utf8"
import "path/filepath"
import "github.com/gorilla/websocket"

var httpServersMu sync.Mutex
var httpServers []*http.Server

// HTTPAuthenticationHook is installed during startup by an engine which needs
// to validate/cache credentials before the normal frontend authentication.
// A nil hook preserves ordinary standalone authentication.
var HTTPAuthenticationHook func(username, password string) bool

// HTTPRequest performs an outbound request assembled by trusted Scheme code.
// Browser-controlled requests are deliberately not forwarded implicitly.
func HTTPRequest(a ...Scmer) Scmer {
	if len(a) != 4 {
		panic("http_request expects method, URL, headers, and body")
	}
	req, err := http.NewRequest(a[0].String(), a[1].String(), strings.NewReader(a[3].String()))
	if err != nil {
		panic(err)
	}
	headers := mustSliceNet("http_request headers", a[2])
	if len(headers)%2 != 0 {
		panic("http_request headers must contain key/value pairs")
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Add(headers[i].String(), headers[i+1].String())
	}
	client := &http.Client{Timeout: 300 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		panic(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		panic(err)
	}
	responseHeaders := make([]Scmer, 0, len(resp.Header)*2)
	for key, values := range resp.Header {
		for _, value := range values {
			responseHeaders = append(responseHeaders, NewString(key), NewString(value))
		}
	}
	return NewSlice([]Scmer{
		NewString("status"), NewInt(int64(resp.StatusCode)),
		NewString("headers"), NewSlice(responseHeaders),
		NewString("body"), NewString(string(body)),
	})
}

func httpHandler(value Scmer) http.Handler {
	if value.GetTag() == tagAny {
		if handler, ok := value.Any().(http.Handler); ok {
			return handler
		}
	}
	if !value.IsProc() && !value.IsNativeFunc() && !value.IsJIT() {
		panic("HTTP handler must be a Scheme callable or native HTTP handler")
	}
	return &HttpServer{callback: value}
}

// HTTPRoute constructs one immutable exact-path router for an explicitly chosen
// listener. Native protocol handlers own their authentication; Scheme fallback
// handlers retain the ordinary HTTP authentication/session boundary.
func HTTPRoute(a ...Scmer) Scmer {
	path := a[0].String()
	if path == "" || path[0] != '/' || strings.ContainsAny(path, "?#") {
		panic("http_route requires an absolute path without query or fragment")
	}
	matched, fallback := httpHandler(a[1]), httpHandler(a[2])
	return NewAny(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == path {
			matched.ServeHTTP(w, req)
		} else {
			fallback.ServeHTTP(w, req)
		}
	}))
}

// build this function into your SCM environment to offer http server capabilities
func HTTPServe(a ...Scmer) Scmer {
	// HTTP endpoint; params: (port, handler, optional bind host)
	port := a[0].String()
	host := ""
	if len(a) > 2 {
		host = a[2].String()
	}
	handler := httpHandler(a[1])
	server := &http.Server{
		Addr:           net.JoinHostPort(host, port),
		Handler:        handler,
		ReadTimeout:    300 * time.Second,
		WriteTimeout:   300 * time.Second,
		MaxHeaderBytes: 1 << 20,
		ConnState: func(conn net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				atomic.AddInt64(&ActiveHTTPConnections, 1)
				atomic.AddInt64(&TotalHTTPRequests, 1)
			case http.StateClosed, http.StateHijacked:
				atomic.AddInt64(&ActiveHTTPConnections, -1)
			}
		},
	}
	// Bind before publishing the server or reporting startup success. A failed
	// listener must reach the caller instead of disappearing in a goroutine.
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		panic(err)
	}
	httpServersMu.Lock()
	httpServers = append(httpServers, server)
	httpServersMu.Unlock()
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			PrintError("HTTP server failed: " + err.Error())
		}
	}()
	// TODO: ListenAndServeTLS
	return NewBool(true)
}

// build this function into your file-local SCM environment to serve static files
func HTTPStaticGetter(wd string) func(...Scmer) Scmer {
	mime.AddExtensionType(".js", "application/javascript")
	mime.AddExtensionType(".html", "text/html")
	mime.AddExtensionType(".svg", "image/svg+xml")

	return func(a ...Scmer) Scmer {
		dir := a[0].String()
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(wd, dir)
		}
		fs := http.FileServer(http.Dir(dir))
		return NewFunc(func(a ...Scmer) Scmer { // req res
			resList := mustSliceNet("static response", a[1])
			reqList := mustSliceNet("static request", a[0])
			Apply(Apply(a[1], NewString("header")), NewString("Content-Type"), NewString(""))
			fs.ServeHTTP(resList[1].Any().(http.ResponseWriter), reqList[1].Any().(*http.Request))
			return NewNil()
		})
	}
}

// HTTPProxy creates a normal (req res) handler, like serveStatic. Scheme
// routing wrappers choose when to invoke it and can delegate other paths to
// their previous handler. Construction performs no upstream request.
func HTTPProxy(a ...Scmer) Scmer {
	if len(a) != 1 {
		panic("serveProxy expects exactly one upstream URL")
	}
	upstream, err := url.Parse(a[0].String())
	if err != nil || upstream.Host == "" || (upstream.Scheme != "http" && upstream.Scheme != "https") || upstream.Fragment != "" {
		panic("serveProxy requires an absolute http(s) upstream URL without a fragment")
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(upstream)
			req.SetXForwarded()
		},
		// Flush each upstream chunk so ordinary streaming responses do not
		// wait for a periodic flush or for the upstream body to finish.
		FlushInterval: -1,
	}
	return NewFunc(func(a ...Scmer) Scmer {
		if len(a) != 2 {
			panic("serveProxy handler expects request and response")
		}
		req := mustSliceNet("proxy request", a[0])
		res := mustSliceNet("proxy response", a[1])
		writer := res[1].Any().(http.ResponseWriter)
		// The outer Scheme HTTP server sets a default content type. The
		// upstream owns this response, including its content type.
		writer.Header().Del("Content-Type")
		proxy.ServeHTTP(writer, req[1].Any().(*http.Request))
		return NewNil()
	})
}

// TODO: implement NewServeMux.Handle(route, http.StripPrefix(pfx, handler))

// HTTP handler with a scheme script underneath
type HttpServer struct {
	callback Scmer
}

func (s *HttpServer) ServeHTTP(res http.ResponseWriter, req *http.Request) {
	res.Header().Set("Content-Type", "text/plain")
	var ss *SessionState
	var querySeq uint64
	query_scm := make([]Scmer, 0)
	for k, v := range req.URL.Query() {
		for _, v2 := range v {
			query_scm = append(query_scm, NewString(k), NewString(v2))
		}
	}
	header_scm := make([]Scmer, 0)
	for k, v := range req.Header {
		for _, v2 := range v {
			header_scm = append(header_scm, NewString(k), NewString(v2))
		}
	}
	// read user/pass from basicauth
	user, pass, upok := req.BasicAuth()
	if !upok {
		// if no basicauth is provided, read from URL
		user = req.URL.User.Username()
		pass, upok = req.URL.User.Password()
	}
	if HTTPAuthenticationHook != nil && !HTTPAuthenticationHook(user, pass) {
		res.Header().Set("WWW-Authenticate", "Basic realm=\"authorization required\"")
		http.Error(res, "Unauthorized", http.StatusUnauthorized)
		return
	}
	req_scm := []Scmer{
		NewString("req"), NewAny(req),
		NewString("method"), NewString(req.Method),
		NewString("host"), NewString(req.Host),
		NewString("path"), NewString(req.URL.Path),
		NewString("query"), NewSlice(query_scm),
		NewString("header"), NewSlice(header_scm),
		NewString("username"), NewString(user),
		NewString("password"), NewString(pass),
		NewString("ip"), NewString(req.RemoteAddr),
		NewString("body"), NewFunc(func(a ...Scmer) Scmer {
			var b strings.Builder
			io.Copy(&b, req.Body)
			req.Body.Close()
			body := b.String()
			if req.Method == http.MethodPost && strings.HasPrefix(req.URL.Path, "/sql/") {
				ss.SetQueryInfo(querySeq, body)
			}
			return NewString(body)
		}),
		NewString("bodyParts"), NewFunc(func(a ...Scmer) Scmer {
			result := []Scmer{}
			var b strings.Builder
			io.Copy(&b, req.Body)
			req.Body.Close()
			s := b.String()
			if s == "" {
				return NewSlice(result)
			}
			state := 0 // 0 -> await =, 1 = await &
			for i := 0; i < len(s); i++ {
				if state == 0 && s[i] == '=' {
					s2, err := url.QueryUnescape(s[:i])
					if err != nil {
						panic(err)
					}
					result = append(result, NewString(s2))
					state = 1
					s = s[i+1:]
					i = 0
				} else if state == 1 && s[i] == '&' {
					s2, err := url.QueryUnescape(s[:i])
					if err != nil {
						panic(err)
					}
					result = append(result, NewString(s2))
					state = 0
					s = s[i+1:]
					i = 0
				}
			}
			if state != 1 {
				panic("invalid post data")
			}
			s2, err := url.QueryUnescape(s)
			if err != nil {
				panic(err)
			}
			result = append(result, NewString(s2))
			return NewSlice(result)
		}),
	}
	var res_lock sync.Mutex
	var jsonText []byte
	outputResult := NewString("ok")
	res_scm := []Scmer{
		NewString("res"), NewAny(res),
		NewString("header"), NewClusterCallback(req.Context(), func(a ...Scmer) Scmer {
			res_lock.Lock()
			res.Header().Set(a[0].String(), a[1].String())
			res_lock.Unlock()
			return NewString("ok")
		}, nil),
		NewString("status"), NewClusterCallback(req.Context(), func(a ...Scmer) Scmer {
			// status after header!
			res_lock.Lock()
			status, _ := strconv.Atoi(a[0].String())
			res.WriteHeader(status)
			res_lock.Unlock()
			return NewString("ok")
		}, nil),
		NewString("print"), NewClusterCallback(req.Context(), func(a ...Scmer) Scmer {
			// naive output
			res_lock.Lock()
			for _, s := range a {
				io.WriteString(res, s.String())
			}
			res_lock.Unlock()
			return NewString("ok")
		}, nil),
		NewString("println"), NewClusterCallback(req.Context(), func(a ...Scmer) Scmer {
			// naive output
			res_lock.Lock()
			io.WriteString(res, a[0].String()+"\n")
			res_lock.Unlock()
			return NewString("ok")
		}, nil),
		NewString("jsonl"), NewClusterCallback(req.Context(), func(a ...Scmer) Scmer {
			// print json line (only assoc)
			res_lock.Lock()
			defer res_lock.Unlock()
			io.WriteString(res, "{")
			dict := mustSliceNet("jsonl", a[0])
			for i, v := range dict {
				if i%2 == 0 {
					// key
					bytes, _ := json.Marshal(v.String())
					res.Write(bytes)
					io.WriteString(res, ": ")
				} else {
					if v.IsBSON() {
						v.Write(res)
					} else if v.IsBufferString() {
						jsonText = appendBufferJSON(jsonText[:0], v, true)
						res.Write(jsonText)
					} else {
						bytes, err := json.Marshal(scmerToGo(v))
						if err != nil {
							panic(err)
						}
						res.Write(bytes)
					}
					if i < len(dict)-1 {
						io.WriteString(res, ", ")
					}
				}
			}
			io.WriteString(res, "}\n")
			return NewString("ok")
		}, &outputResult),
		NewString("websocket"), NewFunc(func(a ...Scmer) Scmer {
			// upgrade to a websocket, params: onMessage, onClose
			onMessage := a[0]
			onClose := NewNil()
			if len(a) > 1 {
				onClose = a[1]
			}
			var upgrader = websocket.Upgrader{
				ReadBufferSize:  1024,
				WriteBufferSize: 1024,
			}
			upgrader.CheckOrigin = func(r *http.Request) bool { return true }
			ws, err := upgrader.Upgrade(res, req, nil)
			if err != nil {
				// TODO: better error handling
				panic(err)
			}
			go func() {
				defer func() {
					if r := recover(); r != nil {
						PrintError("error in websocket receive: " + fmt.Sprint(r))
					}
				}()
				for {
					// websocket read loop
					messageType, msg, err := ws.ReadMessage()
					if err != nil {
						if _, ok := err.(*websocket.CloseError); ok {
							// closed connection
							if !onClose.IsNil() {
								Apply(onClose) // close callback
							}
							return // exit endless loop
						} else {
							// TODO: better error handling
							panic(err)
						}
					}
					if messageType == 1 {
						Apply(onMessage, NewString(string(msg)))
					}
				}
			}()
			// return send callback
			var sendmutex sync.Mutex
			return NewFunc(func(a ...Scmer) Scmer {
				sendmutex.Lock()
				defer sendmutex.Unlock()
				err := ws.WriteMessage(int(a[0].Int()), []byte(a[1].String()))
				if err != nil {
					panic("websocket closed")
				}
				return NewString("ok")
			})
		}),
	}
	if sid := req.Header.Get("X-Session-Id"); sid != "" {
		// A client-selected identifier alone is not session authority. Separate
		// credential scopes before request admission; the authenticated frontend
		// also binds its stable principal incarnation before accessing state.
		key := httpCredentialSessionKey(sid, user, pass, req.Header.Get("Authorization"))
		if v, ok := httpStates.Load(key); ok {
			ss = v.(*SessionState)
		} else {
			candidate := RegisterSession(user, req.RemoteAddr, "")
			actual, loaded := httpStates.LoadOrStore(key, candidate)
			ss = actual.(*SessionState)
			if loaded {
				UnregisterSession(candidate.ID)
			} else if httpSessionAddHook != nil {
				httpSessionAddHook(key, ss)
			}
		}
	} else {
		ss = RegisterSession(user, req.RemoteAddr, "")
		defer UnregisterSession(ss.ID)
		defer ss.ReleaseAllLocks() // non-persistent: release locks when request ends
	}
	ss.Touch()
	querySeq = ss.BeginQuery("Query", req.Method+" "+req.URL.Path)
	ctx, cancel := context.WithCancel(req.Context())
	ss.SetCancel(querySeq, cancel)
	ss.SetQueryContext(querySeq, ctx)
	defer cancel()
	defer ss.EndQuery(querySeq, "Sleep", "")
	scmSession := ss.GetOrCreateScmSession()
	req_scm = append(req_scm,
		NewString("__session"),
		scmSession,
		NewString("__session_state"),
		NewAny(ss),
		NewString("__query_seq"),
		NewInt(int64(querySeq)),
	)
	// Watch for HTTP client disconnect and propagate to session kill
	reqDone := make(chan struct{})
	defer close(reqDone)
	go func(seq uint64) {
		select {
		case <-req.Context().Done():
			ss.KillQuery(seq)
		case <-reqDone:
		}
	}(querySeq)
	contextFn := func() {
		// catch panics and print out 500 Internal Server Error
		defer func() {
			if r := recover(); r != nil {
				// A streaming handler may have committed headers and a body prefix.
				// Let net/http abort that connection instead of appending a 500
				// response to the partially forwarded upstream body.
				if r == http.ErrAbortHandler {
					panic(r)
				}
				if fmt.Sprint(r) != "websocket closed" {
					PrintError("error in http handler: " + fmt.Sprint(r))
				}
				// try to write error response; silently ignore if connection was hijacked (e.g. websocket)
				func() {
					defer func() { recover() }()
					res.Header().Set("Content-Type", "text/plain")
					res.WriteHeader(500)
					io.WriteString(res, "500 Internal Server Error: ")
					io.WriteString(res, fmt.Sprint(r))
				}()
			}
		}()
		Apply(s.callback, NewSlice(req_scm), NewSlice(res_scm))
	}
	contextFn()
}

func scmerToGo(v Scmer) any {
	switch v.GetTag() {
	case tagNil:
		return nil
	case tagBool:
		return v.Bool()
	case tagInt:
		return v.Int()
	case tagFloat:
		return v.Float()
	case tagString, tagCString, tagBString, tagConcat:
		// encoding/json replaces invalid text with U+FFFD. Delegate raw
		// bytes to the existing lossless Scmer JSON representation.
		text := v.String()
		if !utf8.ValidString(text) {
			return NewString(text)
		}
		return text
	case tagSymbol:
		return v.String()
	case tagBSON:
		return json.RawMessage(bsonText(v))
	case tagSlice:
		list := v.Slice()
		out := make([]any, len(list))
		for i, item := range list {
			out[i] = scmerToGo(item)
		}
		return out
	case tagFastDict:
		fd := v.FastDict()
		if fd == nil {
			return []any{}
		}
		out := make([]any, len(fd.Pairs))
		for i, item := range fd.Pairs {
			out[i] = scmerToGo(item)
		}
		return out
	case tagAny:
		return v.Any()
	default:
		return v.String()
	}
}

// hasActiveMySQLQueries returns true if any MySQL session is currently executing a query.
func hasActiveMySQLQueries() bool {
	active := false
	mysqlStates.Range(func(_, v any) bool {
		if strPtr(&v.(*SessionState).Command) == "Query" {
			active = true
			return false
		}
		return true
	})
	return active
}

// ShutdownServers stops all servers, drains in-flight requests, kills remaining sessions,
// waits for all kills to propagate, then returns so the caller can proceed with cleanup.
//
// Sequence:
//  1. Stop accepting new connections (MySQL listeners closed, HTTP listeners closed via Shutdown).
//  2. Drain: wait up to drainSeconds for in-flight requests to finish on their own.
//  3. Kill: send Kill() to every registered session.
//  4. Wait: poll until all MySQL queries have exited their panic-recovery paths (max 5 s).
//  5. HTTP: wait for HTTP handlers to finish (they exit quickly after Kill).
func ShutdownServers(drainSeconds int) {
	if drainSeconds <= 0 {
		drainSeconds = 10
	}
	drainDeadline := time.Now().Add(time.Duration(drainSeconds) * time.Second)

	// Phase 1: stop accepting new connections.
	mysqlListenersMu.Lock()
	listeners := mysqlListeners
	mysqlListeners = nil
	mysqlListenersMu.Unlock()
	for _, l := range listeners {
		func() { defer func() { recover() }(); l.Close() }()
	}
	httpServersMu.Lock()
	servers := httpServers
	httpServers = nil
	httpServersMu.Unlock()
	// HTTP Shutdown runs concurrently: stops new accepts and drains handlers.
	httpDone := make(chan struct{})
	go func() {
		defer close(httpDone)
		ctx, cancel := context.WithDeadline(context.Background(), drainDeadline)
		defer cancel()
		for _, srv := range servers {
			srv.Shutdown(ctx)
		}
	}()

	// Phase 2: drain — wait for in-flight MySQL queries to finish voluntarily.
	for time.Now().Before(drainDeadline) {
		if !hasActiveMySQLQueries() {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Phase 3: kill all remaining sessions.
	for _, ss := range Snapshot() {
		ss.Kill()
	}

	// Phase 4: wait for kills to propagate through panic-recovery paths (max 5 s).
	killDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(killDeadline) {
		if !hasActiveMySQLQueries() {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Phase 5: wait for HTTP handlers to exit (Kill already caused them to panic out).
	<-httpDone
}

func mustSliceNet(ctx string, v Scmer) []Scmer {
	if v.IsSlice() {
		return v.Slice()
	}
	if v.IsFastDict() {
		fd := v.FastDict()
		if fd == nil {
			return []Scmer{}
		}
		return fd.Pairs
	}
	panic(fmt.Sprintf("%s expects list", ctx))
}
