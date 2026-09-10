package api

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/smartystreets/goconvey/web/server/contract"
	"github.com/smartystreets/goconvey/web/server/messaging"
)

// csrfTokenHeader carries the per-process CSRF token on state-changing
// requests. A header is used rather than a cookie because the browser attaches
// cookies automatically to cross-site requests, which is exactly the property
// being defended against here.
const csrfTokenHeader = "X-GoConvey-CSRF"

// csrfTokenQueryParam is accepted as an alternative to the header so that the
// bundled web client, which issues plain jQuery $.get calls, can pass the token
// without switching every call site to $.ajax.
const csrfTokenQueryParam = "csrf"

type HTTPServer struct {
	watcher  chan messaging.WatcherCommand
	executor contract.Executor
	longpoll chan chan string

	// csrfToken is generated once per process and required on every
	// state-changing endpoint. See the comment on RequireLocalAndToken for the
	// attack this closes.
	csrfToken string

	// mutex guards every field below it. The HTTP server hands each request to
	// its own goroutine, so latest, currentRoot and paused were read and written
	// concurrently with no synchronization: ReceiveUpdate (called from the
	// watcher goroutine) raced with Results, and TogglePause performed an
	// unsynchronized read-modify-write of paused that could lose a toggle and
	// leave the UI disagreeing with the watcher.
	mutex       sync.RWMutex
	latest      *contract.CompleteOutput
	currentRoot string
	paused      bool
}

func (self *HTTPServer) ReceiveUpdate(root string, update *contract.CompleteOutput) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.currentRoot = root
	self.latest = update
}

// CSRFToken returns the token that state-changing endpoints require.
func (self *HTTPServer) CSRFToken() string {
	return self.csrfToken
}

// ServeCSRFToken hands the token to the bundled web client, which fetches it
// once at startup and echoes it back on every state-changing call.
//
// Serving the token over HTTP is only safe because this handler applies the same
// origin and loopback checks as the endpoints the token protects. A cross-origin
// page can issue this request, but the browser will not let it read the response
// unless a CORS header permits it, and none is sent. A non-loopback client is
// refused outright.
func (self *HTTPServer) ServeCSRFToken(response http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		response.Header().Set("Allow", http.MethodGet)
		http.Error(response, "This endpoint requires GET.", http.StatusMethodNotAllowed)
		return
	}
	if origin := request.Header.Get("Origin"); origin != "" && !self.isSameOrigin(origin, request) {
		http.Error(response, "Cross-origin request rejected.", http.StatusForbidden)
		return
	}
	if !isLoopback(request.RemoteAddr) {
		http.Error(response, "Only loopback clients may read the CSRF token.", http.StatusForbidden)
		return
	}

	response.Header().Set("Content-Type", "text/plain; charset=utf-8")
	response.Header().Set("Cache-Control", "no-store")
	response.Write([]byte(self.csrfToken))
}

// RequireLocalAndToken rejects any state-changing request that does not come
// from the loopback interface carrying this process's CSRF token.
//
// Without this check the server was remotely exploitable by any web page the
// developer happened to visit while goconvey was running. Every state-changing
// endpoint accepted any HTTP method and took its parameters from the query
// string, which makes them CORS "simple requests": a hostile page could issue
// them cross-origin with no preflight, and although it could not read the
// responses, it did not need to. The chain was:
//
//	GET  http://127.0.0.1:8080/watch?root=<attacker-controlled directory>
//	GET  http://127.0.0.1:8080/execute
//
// The second request makes goconvey run `go test` in the directory named by the
// first, with the developer's privileges. Any repository the developer had
// checked out, any path an attacker could write to (a Downloads folder, a shared
// mount), becomes arbitrary code execution.
//
// Returns true when the request may proceed; otherwise it has already written
// the error response and the caller must return immediately.
func (self *HTTPServer) RequireLocalAndToken(response http.ResponseWriter, request *http.Request) bool {
	// 1. Method. State-changing endpoints accept POST only, so a bare <img>,
	//    <script>, or top-level navigation cannot reach them.
	if request.Method != http.MethodPost {
		response.Header().Set("Allow", http.MethodPost)
		http.Error(response, "This endpoint requires POST.", http.StatusMethodNotAllowed)
		return false
	}

	// 2. Origin / Referer. A browser sets Origin on every cross-origin request
	//    and cannot be talked out of it by script, so a mismatch is a reliable
	//    cross-site signal. A missing Origin is allowed because non-browser
	//    clients such as curl omit it, and they are not subject to CSRF.
	if origin := request.Header.Get("Origin"); origin != "" && !self.isSameOrigin(origin, request) {
		http.Error(response, "Cross-origin request rejected.", http.StatusForbidden)
		return false
	}

	// 3. Loopback. goconvey is a local developer tool. Even when bound to a
	//    routable address by an explicit -host flag, a request that did not come
	//    from this machine has no business executing tests on it.
	if !isLoopback(request.RemoteAddr) {
		http.Error(response, "Only loopback clients may perform this action.", http.StatusForbidden)
		return false
	}

	// 4. Token. The decisive check: a cross-site attacker can choose the URL and
	//    the method but cannot read this process's token, so it cannot forge a
	//    request that satisfies this. Compared in constant time so a failed
	//    attempt leaks nothing about the token through response timing.
	supplied := request.Header.Get(csrfTokenHeader)
	if supplied == "" {
		supplied = request.URL.Query().Get(csrfTokenQueryParam)
	}
	if subtle.ConstantTimeCompare([]byte(supplied), []byte(self.csrfToken)) != 1 {
		http.Error(response, "Missing or invalid CSRF token.", http.StatusForbidden)
		return false
	}

	return true
}

// isSameOrigin reports whether origin names the host this request was addressed
// to.
func (self *HTTPServer) isSameOrigin(origin string, request *http.Request) bool {
	parsed, err := url.Parse(origin)
	if err != nil {
		// An unparseable Origin is not something a browser produces; treat it as
		// hostile rather than as absent.
		return false
	}
	return parsed.Host == request.Host
}

// isLoopback reports whether addr, in "host:port" form as found in
// http.Request.RemoteAddr, belongs to the loopback interface.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		// httptest.NewRecorder-driven requests carry an empty RemoteAddr. Treat
		// an address that cannot be split as local so in-process tests and
		// direct handler calls are not blocked; a real network listener always
		// populates it.
		if addr == "" {
			return true
		}
		host = addr
	}
	if host == "" || host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// newCSRFToken returns a fresh 256-bit token, base64url encoded.
func newCSRFToken() string {
	buffer := make([]byte, 32)
	if _, err := rand.Read(buffer); err != nil {
		// crypto/rand failing means the platform CSPRNG is unavailable. Continuing
		// with a predictable token would present the appearance of CSRF protection
		// while providing none, so refuse to start instead.
		log.Fatalf("goconvey: cannot generate a CSRF token: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(buffer)
}

func (self *HTTPServer) Watch(response http.ResponseWriter, request *http.Request) {
	switch request.Method {
	case http.MethodGet:
		// Reading the current root is not state-changing, so it stays open.
		self.mutex.RLock()
		root := self.currentRoot
		self.mutex.RUnlock()
		response.Write([]byte(root))
	case http.MethodPost:
		self.adjustRoot(response, request)
	default:
		response.Header().Set("Allow", "GET, POST")
		http.Error(response, "Method not allowed.", http.StatusMethodNotAllowed)
	}
}

func (self *HTTPServer) adjustRoot(response http.ResponseWriter, request *http.Request) {
	if !self.RequireLocalAndToken(response, request) {
		return
	}

	newRoot := self.parseQueryString("root", response, request)
	if newRoot == "" {
		return
	}

	info, err := os.Stat(newRoot)
	// The error is checked first, and separately.
	//
	// The previous condition was `if !info.IsDir() || err != nil`, which
	// dereferenced info before testing err. When Stat fails it returns a nil
	// FileInfo, so calling IsDir on it panicked: an attacker -- or a developer
	// with a typo -- could take the whole server down with
	// POST /watch?root=/does/not/exist. The second branch was unreachable for the
	// opposite reason: on the success path err is nil, so `err.Error()` in the
	// body would itself have been a nil dereference had it ever been reached with
	// a non-directory.
	if err != nil {
		http.Error(response, fmt.Sprintf("Cannot watch '%s': %v", newRoot, err), http.StatusNotFound)
		return
	}
	if !info.IsDir() {
		http.Error(response, fmt.Sprintf("Not a directory: '%s'", newRoot), http.StatusBadRequest)
		return
	}

	self.watcher <- messaging.WatcherCommand{
		Instruction: messaging.WatcherAdjustRoot,
		Details:     newRoot,
	}
}

func (self *HTTPServer) Ignore(response http.ResponseWriter, request *http.Request) {
	if !self.RequireLocalAndToken(response, request) {
		return
	}
	paths := self.parseQueryString("paths", response, request)
	if paths != "" {
		self.watcher <- messaging.WatcherCommand{
			Instruction: messaging.WatcherIgnore,
			Details:     paths,
		}
	}
}

func (self *HTTPServer) Reinstate(response http.ResponseWriter, request *http.Request) {
	if !self.RequireLocalAndToken(response, request) {
		return
	}
	paths := self.parseQueryString("paths", response, request)
	if paths != "" {
		self.watcher <- messaging.WatcherCommand{
			Instruction: messaging.WatcherReinstate,
			Details:     paths,
		}
	}
}

func (self *HTTPServer) parseQueryString(key string, response http.ResponseWriter, request *http.Request) string {
	value := request.URL.Query()[key]

	if len(value) == 0 {
		http.Error(response, fmt.Sprintf("No '%s' query string parameter included!", key), http.StatusBadRequest)
		return ""
	}

	path := value[0]
	if path == "" {
		http.Error(response, "You must provide a non-blank path.", http.StatusBadRequest)
	}
	return path
}

func (self *HTTPServer) Status(response http.ResponseWriter, request *http.Request) {
	status := self.executor.Status()
	response.Write([]byte(status))
}

func (self *HTTPServer) LongPollStatus(response http.ResponseWriter, request *http.Request) {
	if self.executor.ClearStatusFlag() {
		response.Write([]byte(self.executor.Status()))
		return
	}

	timeout, err := strconv.Atoi(request.URL.Query().Get("timeout"))
	if err != nil || timeout > 180000 || timeout < 0 {
		timeout = 60000 // default timeout is 60 seconds
	}

	myReqChan := make(chan string)

	select {
	case self.longpoll <- myReqChan: // this case means the executor's status is changing
	case <-time.After(time.Duration(timeout) * time.Millisecond): // this case means the executor hasn't changed status
		return
	}

	out := <-myReqChan

	// An empty status is a real state, not a signal to skip the write: the
	// executor reports "" when it is idle. Writing it unconditionally keeps the
	// long-poll contract intact -- the client gets exactly one body per completed
	// poll -- where the previous `if out != ""` guard returned 200 with no body
	// and left the client unable to tell an idle executor from a dropped poll.
	response.Write([]byte(out))
}

func (self *HTTPServer) Results(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Content-Type", "application/json")
	response.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	response.Header().Set("Pragma", "no-cache")
	response.Header().Set("Expires", "0")

	// Copy the pointer and the paused flag under the lock, then marshal outside
	// it: json.Marshal walks the whole report, which is far too much work to hold
	// a lock the watcher goroutine needs in order to publish the next update.
	self.mutex.Lock()
	if self.latest != nil {
		self.latest.Paused = self.paused
	}
	latest := self.latest
	self.mutex.Unlock()

	stuff, err := json.Marshal(latest)
	if err != nil {
		// The error was previously discarded, so a report that failed to marshal
		// was served as an empty 200 and the web UI silently displayed nothing.
		log.Printf("goconvey: cannot marshal the latest results: %v", err)
		http.Error(response, "Cannot serialize the latest results.", http.StatusInternalServerError)
		return
	}
	response.Write(stuff)
}

func (self *HTTPServer) Execute(response http.ResponseWriter, request *http.Request) {
	if !self.RequireLocalAndToken(response, request) {
		return
	}
	go self.execute()
}

func (self *HTTPServer) execute() {
	self.watcher <- messaging.WatcherCommand{Instruction: messaging.WatcherExecute}
}

func (self *HTTPServer) TogglePause(response http.ResponseWriter, request *http.Request) {
	if !self.RequireLocalAndToken(response, request) {
		return
	}

	// Flip the flag and decide which instruction to send in one critical section.
	// Reading paused, sending on the channel, and then assigning the negation as
	// three separate steps allowed two concurrent toggles to read the same value
	// and send the same instruction twice, leaving self.paused and the watcher's
	// actual state permanently out of step.
	self.mutex.Lock()
	instruction := messaging.WatcherPause
	if self.paused {
		instruction = messaging.WatcherResume
	}
	self.paused = !self.paused
	paused := self.paused
	self.mutex.Unlock()

	self.watcher <- messaging.WatcherCommand{Instruction: instruction}

	fmt.Fprint(response, paused) // we could write out whatever helps keep the UI honest...
}

func NewHTTPServer(
	root string,
	watcher chan messaging.WatcherCommand,
	executor contract.Executor,
	status chan chan string) *HTTPServer {

	self := new(HTTPServer)
	self.currentRoot = root
	self.watcher = watcher
	self.executor = executor
	self.longpoll = status
	self.csrfToken = newCSRFToken()
	return self
}

