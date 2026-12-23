// untested sections: 3

package ghttp

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/onsi/gomega"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/internal/gutil"
	"github.com/onsi/gomega/types"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/protoadapt"
	"google.golang.org/protobuf/runtime/protoiface"
)

type GHTTPWithGomega struct {
	gomega Gomega
}

func NewGHTTPWithGomega(gomega Gomega) *GHTTPWithGomega {
	return &GHTTPWithGomega{
		gomega: gomega,
	}
}

// CombineHandler takes variadic list of handlers and produces one handler
// that calls each handler in order.
func CombineHandlers(handlers ...http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		for _, handler := range handlers {
			handler(w, req)
		}
	}
}

// VerifyRequest returns a handler that verifies that a request uses the specified method to connect to the specified path
// You may also pass in an optional rawQuery string which is tested against the request's `req.URL.RawQuery`
//
// For path, you may pass in a string, in which case strict equality will be applied
// Alternatively you can pass in a matcher (ContainSubstring("/foo") and MatchRegexp("/foo/[a-f0-9]+") for example)
func (g GHTTPWithGomega) VerifyRequest(method string, path any, rawQuery ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		g.gomega.Expect(req.Method).Should(Equal(method), "Method mismatch")
		switch p := path.(type) {
		case types.GomegaMatcher:
			g.gomega.Expect(req.URL.Path).Should(p, "Path mismatch")
		default:
			g.gomega.Expect(req.URL.Path).Should(Equal(path), "Path mismatch")
		}
		if len(rawQuery) > 0 {
			values, err := url.ParseQuery(rawQuery[0])
			g.gomega.Expect(err).ShouldNot(HaveOccurred(), "Expected RawQuery is malformed")

			g.gomega.Expect(req.URL.Query()).Should(Equal(values), "RawQuery mismatch")
		}
	}
}

// VerifyContentType returns a handler that verifies that a request has a Content-Type header set to the
// specified value
func (g GHTTPWithGomega) VerifyContentType(contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		g.gomega.Expect(req.Header.Get("Content-Type")).Should(Equal(contentType))
	}
}

// VerifyMimeType returns a handler that verifies that a request has a specified mime type set
// in Content-Type header
func (g GHTTPWithGomega) VerifyMimeType(mimeType string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		g.gomega.Expect(strings.Split(req.Header.Get("Content-Type"), ";")[0]).Should(Equal(mimeType))
	}
}

// VerifyBasicAuth returns a handler that verifies the request contains a BasicAuth Authorization header
// matching the passed in username and password
func (g GHTTPWithGomega) VerifyBasicAuth(username string, password string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		auth := req.Header.Get("Authorization")
		g.gomega.Expect(auth).ShouldNot(Equal(""), "Authorization header must be specified")

		decoded, err := base64.StdEncoding.DecodeString(auth[6:])
		g.gomega.Expect(err).ShouldNot(HaveOccurred())

		g.gomega.Expect(string(decoded)).Should(Equal(fmt.Sprintf("%s:%s", username, password)), "Authorization mismatch")
	}
}

// VerifyHeader returns a handler that verifies the request contains the passed in headers.
// The passed in header keys are first canonicalized via http.CanonicalHeaderKey.
//
// The request must contain *all* the passed in headers, but it is allowed to have additional headers
// beyond the passed in set.
func (g GHTTPWithGomega) VerifyHeader(header http.Header) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		for key, values := range header {
			key = http.CanonicalHeaderKey(key)
			g.gomega.Expect(req.Header[key]).Should(Equal(values), "Header mismatch for key: %s", key)
		}
	}
}

// VerifyHeaderKV returns a handler that verifies the request contains a header matching the passed in key and values
// (recall that a `http.Header` is a mapping from string (key) to []string (values))
// It is a convenience wrapper around `VerifyHeader` that allows you to avoid having to create an `http.Header` object.
func (g GHTTPWithGomega) VerifyHeaderKV(key string, values ...string) http.HandlerFunc {
	return g.VerifyHeader(http.Header{key: values})
}

// VerifyHost returns a handler that verifies the host of a request matches the expected host
// Host is a special header in net/http, which is not set on the request.Header but rather on the Request itself
//
// Host may be a string or a matcher
func (g GHTTPWithGomega) VerifyHost(host any) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		switch p := host.(type) {
		case types.GomegaMatcher:
			g.gomega.Expect(req.Host).Should(p, "Host mismatch")
		default:
			g.gomega.Expect(req.Host).Should(Equal(host), "Host mismatch")
		}
	}
}

// VerifyBody returns a handler that verifies that the body of the request matches the passed in byte array.
// It does this using Equal().
func (g GHTTPWithGomega) VerifyBody(expectedBody []byte) http.HandlerFunc {
	return CombineHandlers(
		func(w http.ResponseWriter, req *http.Request) {
			body, err := gutil.ReadAll(req.Body)
			req.Body.Close()
			g.gomega.Expect(err).ShouldNot(HaveOccurred())
			g.gomega.Expect(body).Should(Equal(expectedBody), "Body Mismatch")
		},
	)
}

// VerifyJSON returns a handler that verifies that the body of the request is a valid JSON representation
// matching the passed in JSON string.  It does this using Gomega's MatchJSON method
//
// VerifyJSON also verifies that the request's content type is application/json
func (g GHTTPWithGomega) VerifyJSON(expectedJSON string) http.HandlerFunc {
	return CombineHandlers(
		g.VerifyMimeType("application/json"),
		func(w http.ResponseWriter, req *http.Request) {
			body, err := gutil.ReadAll(req.Body)
			req.Body.Close()
			g.gomega.Expect(err).ShouldNot(HaveOccurred())
			g.gomega.Expect(body).Should(MatchJSON(expectedJSON), "JSON Mismatch")
		},
	)
}

// VerifyJSONRepresenting is similar to VerifyJSON.  Instead of taking a JSON string, however, it
// takes an arbitrary JSON-encodable object and verifies that the requests's body is a JSON representation
// that matches the object
func (g GHTTPWithGomega) VerifyJSONRepresenting(object any) http.HandlerFunc {
	data, err := json.Marshal(object)
	g.gomega.Expect(err).ShouldNot(HaveOccurred())
	return CombineHandlers(
		g.VerifyMimeType("application/json"),
		g.VerifyJSON(string(data)),
	)
}

// VerifyForm returns a handler that verifies a request contains the specified form values.
//
// The request must contain *all* of the specified values, but it is allowed to have additional
// form values beyond the passed in set.
//
// Both URL-encoded and multipart/form-data requests are supported.  For multipart requests only the
// non-file fields are checked; use VerifyFormFile to verify uploaded files.
//
// Verifying a form parses the request, which consumes its body: a later VerifyBody in the same
// CombineHandlers will not see the raw body.  Parsing is idempotent, so any number of form verifiers can be combined.
//
// If a key appears in both the query string and the body, net/http orders its values differently for urlencoded
// and multipart requests, so VerifyFormKV with several values for such a key is order-sensitive.
func (g GHTTPWithGomega) VerifyForm(values url.Values) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !g.parseForm(r) {
			return
		}
		for key, vals := range values {
			g.gomega.Expect(r.Form[key]).Should(Equal(vals), "Form mismatch for key: %s", key)
		}
	}
}

// VerifyFormKV returns a handler that verifies a request contains a form key with the specified values.
//
// It is a convenience wrapper around `VerifyForm` that lets you avoid having to create a `url.Values` object.
func (g GHTTPWithGomega) VerifyFormKV(key string, values ...string) http.HandlerFunc {
	return g.VerifyForm(url.Values{key: values})
}

// VerifyFormFile returns a handler that verifies a multipart/form-data request includes a file
// uploaded under the form field key.
//
// filename is a string or a Gomega matcher.  contents is a string, a []byte, or a Gomega matcher;
// matchers receive the file's contents as a string, so matchers like ContainSubstring and MatchJSON work.
// Plain values are compared with Equal.
//
// If exactly one file was uploaded under key, a mismatch fails the test and says whether the filename
// or the contents did not match.  If several files were uploaded under key, the verification passes if any one
// of them satisfies both filename and contents; otherwise it fails and lists the filenames received.
//
// The test also fails if the request is not multipart/form-data or has no file under key.
//
// Verifying a file parses the request, which consumes its body: a later VerifyBody in the same
// CombineHandlers will not see the raw body.  Parsing is idempotent, so VerifyForm, VerifyFormKV and
// VerifyFormFile can be freely combined.
func (g GHTTPWithGomega) VerifyFormFile(key string, filename any, contents any) http.HandlerFunc {
	filenameExpected, filenameMatcher := g.formFileExpectation("filename", filename)
	contentsExpected, contentsMatcher := g.formFileExpectation("contents", contents)
	return func(w http.ResponseWriter, r *http.Request) {
		mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if !g.gomega.Expect(mediaType).Should(Equal("multipart/form-data"), "VerifyFormFile requires a multipart/form-data request") {
			return
		}
		if !g.parseForm(r) {
			return
		}
		keys := slices.Sorted(maps.Keys(r.MultipartForm.File))
		if !g.gomega.Expect(keys).Should(ContainElement(key), "Form has no file for key %q", key) {
			return
		}
		headers := r.MultipartForm.File[key]
		names := make([]string, len(headers))
		data := make([]string, len(headers))
		for i, header := range headers {
			names[i] = header.Filename
			f, err := header.Open()
			if !g.gomega.Expect(err).ShouldNot(HaveOccurred(), "Could not open form file %q", header.Filename) {
				return
			}
			b, err := io.ReadAll(f)
			f.Close()
			if !g.gomega.Expect(err).ShouldNot(HaveOccurred(), "Could not read form file %q", header.Filename) {
				return
			}
			data[i] = string(b)
		}
		if len(headers) == 1 {
			if g.gomega.Expect(names[0]).Should(filenameMatcher, "Form file %q filename", key) {
				g.gomega.Expect(data[0]).Should(contentsMatcher, "Form file %q contents", key)
			}
			return
		}
		if !g.gomega.Expect(names).Should(ContainElement(filenameExpected), "No file under form key %q has a matching filename", key) {
			return
		}
		var candidates []string
		for i := range names {
			if ok, err := filenameMatcher.Match(names[i]); err == nil && ok {
				candidates = append(candidates, data[i])
			}
		}
		g.gomega.Expect(candidates).Should(ContainElement(contentsExpected), "No file under form key %q with a matching filename has matching contents.  Files received: %q", key, names)
	}
}

// parseForm parses the request itself (not a copy) so that every verifier in a CombineHandlers sees the form.
// It reports whether parsing succeeded.
func (g GHTTPWithGomega) parseForm(r *http.Request) bool {
	var err error
	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType == "multipart/form-data" {
		err = r.ParseMultipartForm(32 << 20)
	} else {
		err = r.ParseForm()
	}
	return g.gomega.Expect(err).ShouldNot(HaveOccurred(), "Could not parse the request's form")
}

// formFileExpectation returns the expectation to hand to Gomega (a matcher or a plain string, so failure
// output reads naturally) along with a matcher for filtering files in the multi-file case.
func (g GHTTPWithGomega) formFileExpectation(what string, expected any) (any, types.GomegaMatcher) {
	switch v := expected.(type) {
	case types.GomegaMatcher:
		return v, v
	case string:
		return v, Equal(v)
	case []byte:
		if what == "contents" {
			return string(v), Equal(string(v))
		}
	}
	g.gomega.Expect(expected).Should(BeAssignableToTypeOf(""), "VerifyFormFile %s must be a string, a Gomega matcher or (for contents) a []byte, got %T", what, expected)
	return "", Equal("")
}

// VerifyProtoRepresenting returns a handler that verifies that the body of the request is a valid protobuf
// representation of the passed message.
//
// VerifyProtoRepresenting also verifies that the request's content type is application/x-protobuf
func (g GHTTPWithGomega) VerifyProtoRepresenting(expected protoiface.MessageV1) http.HandlerFunc {
	return CombineHandlers(
		g.VerifyContentType("application/x-protobuf"),
		func(w http.ResponseWriter, req *http.Request) {
			body, err := gutil.ReadAll(req.Body)
			g.gomega.Expect(err).ShouldNot(HaveOccurred())
			req.Body.Close()

			expectedType := reflect.TypeOf(expected)
			actualValuePtr := reflect.New(expectedType.Elem())

			actual, ok := actualValuePtr.Interface().(protoiface.MessageV1)
			g.gomega.Expect(ok).Should(BeTrueBecause("Message value should be a protoiface.MessageV1"))

			err = proto.Unmarshal(body, protoadapt.MessageV2Of(actual))
			g.gomega.Expect(err).ShouldNot(HaveOccurred(), "Failed to unmarshal protobuf")

			g.gomega.Expect(proto.Equal(protoadapt.MessageV2Of(expected), protoadapt.MessageV2Of(actual))).
				Should(BeTrue(), "ProtoBuf Mismatch")
		},
	)
}

func copyHeader(src http.Header, dst http.Header) {
	maps.Copy(dst, src)
}

/*
RespondWith returns a handler that responds to a request with the specified status code and body

Body may be a string or []byte

Also, RespondWith can be given an optional http.Header.  The headers defined therein will be added to the response headers.
*/
func (g GHTTPWithGomega) RespondWith(statusCode int, body any, optionalHeader ...http.Header) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if len(optionalHeader) == 1 {
			copyHeader(optionalHeader[0], w.Header())
		}
		w.WriteHeader(statusCode)
		switch x := body.(type) {
		case string:
			w.Write([]byte(x))
		case []byte:
			w.Write(x)
		default:
			g.gomega.Expect(body).Should(BeNil(), "Invalid type for body.  Should be string or []byte.")
		}
	}
}

/*
RespondWithPtr returns a handler that responds to a request with the specified status code and body

Unlike RespondWith, you pass RespondWithPtr a pointer to the status code and body allowing different tests
to share the same setup but specify different status codes and bodies.

Also, RespondWithPtr can be given an optional http.Header.  The headers defined therein will be added to the response headers.
Since the http.Header can be mutated after the fact you don't need to pass in a pointer.
*/
func (g GHTTPWithGomega) RespondWithPtr(statusCode *int, body any, optionalHeader ...http.Header) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if len(optionalHeader) == 1 {
			copyHeader(optionalHeader[0], w.Header())
		}
		w.WriteHeader(*statusCode)
		if body != nil {
			switch x := (body).(type) {
			case *string:
				w.Write([]byte(*x))
			case *[]byte:
				w.Write(*x)
			default:
				g.gomega.Expect(body).Should(BeNil(), "Invalid type for body.  Should be string or []byte.")
			}
		}
	}
}

/*
RespondWithJSONEncoded returns a handler that responds to a request with the specified status code and a body
containing the JSON-encoding of the passed in object

Also, RespondWithJSONEncoded can be given an optional http.Header.  The headers defined therein will be added to the response headers.
*/
func (g GHTTPWithGomega) RespondWithJSONEncoded(statusCode int, object any, optionalHeader ...http.Header) http.HandlerFunc {
	data, err := json.Marshal(object)
	g.gomega.Expect(err).ShouldNot(HaveOccurred())

	var headers http.Header
	if len(optionalHeader) == 1 {
		headers = optionalHeader[0]
	} else {
		headers = make(http.Header)
	}
	if _, found := headers["Content-Type"]; !found {
		headers["Content-Type"] = []string{"application/json"}
	}
	return g.RespondWith(statusCode, string(data), headers)
}

/*
RespondWithJSONEncodedPtr behaves like RespondWithJSONEncoded but takes a pointer
to a status code and object.

This allows different tests to share the same setup but specify different status codes and JSON-encoded
objects.

Also, RespondWithJSONEncodedPtr can be given an optional http.Header.  The headers defined therein will be added to the response headers.
Since the http.Header can be mutated after the fact you don't need to pass in a pointer.
*/
func (g GHTTPWithGomega) RespondWithJSONEncodedPtr(statusCode *int, object any, optionalHeader ...http.Header) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		data, err := json.Marshal(object)
		g.gomega.Expect(err).ShouldNot(HaveOccurred())
		var headers http.Header
		if len(optionalHeader) == 1 {
			headers = optionalHeader[0]
		} else {
			headers = make(http.Header)
		}
		if _, found := headers["Content-Type"]; !found {
			headers["Content-Type"] = []string{"application/json"}
		}
		copyHeader(headers, w.Header())
		w.WriteHeader(*statusCode)
		w.Write(data)
	}
}

// RespondWithProto returns a handler that responds to a request with the specified status code and a body
// containing the protobuf serialization of the provided message.
//
// Also, RespondWithProto can be given an optional http.Header.  The headers defined therein will be added to the response headers.
func (g GHTTPWithGomega) RespondWithProto(statusCode int, message protoadapt.MessageV1, optionalHeader ...http.Header) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		data, err := proto.Marshal(protoadapt.MessageV2Of(message))
		g.gomega.Expect(err).ShouldNot(HaveOccurred())

		var headers http.Header
		if len(optionalHeader) == 1 {
			headers = optionalHeader[0]
		} else {
			headers = make(http.Header)
		}
		if _, found := headers["Content-Type"]; !found {
			headers["Content-Type"] = []string{"application/x-protobuf"}
		}
		copyHeader(headers, w.Header())

		w.WriteHeader(statusCode)
		w.Write(data)
	}
}

// OrderedHandlers returns a handler that dispatches successive requests to the passed-in handlers in turn:
// the first request goes to handlers[0], the second to handlers[1], and so on.
// It is intended for use with Server.RouteToHandler when a route must respond differently on successive calls.
// (To run several handlers against a single request use CombineHandlers.)
//
// Once exhausted, further requests fail the test, regardless of the server's AllowUnhandledRequests setting.
// The call count lives in the returned handler, so construct a fresh one per spec.
func (g GHTTPWithGomega) OrderedHandlers(handlers ...http.HandlerFunc) http.HandlerFunc {
	var lock sync.Mutex
	count := 0

	return func(w http.ResponseWriter, req *http.Request) {
		lock.Lock()
		var handler http.HandlerFunc
		if count < len(handlers) {
			handler = handlers[count]
			count++
		}
		lock.Unlock()

		if handler != nil {
			handler(w, req)
			return
		}

		formatted, err := httputil.DumpRequest(req, true)
		g.gomega.Expect(err).NotTo(HaveOccurred(), "Encountered error while dumping HTTP request")
		g.gomega.Expect(string(formatted)).Should(BeNil(), fmt.Sprintf("Received Unhandled Request: all %d OrderedHandlers already used", len(handlers)))
	}
}

func VerifyRequest(method string, path any, rawQuery ...string) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).VerifyRequest(method, path, rawQuery...)
}

func VerifyContentType(contentType string) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).VerifyContentType(contentType)
}

func VerifyMimeType(mimeType string) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).VerifyMimeType(mimeType)
}

func VerifyBasicAuth(username string, password string) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).VerifyBasicAuth(username, password)
}

func VerifyHeader(header http.Header) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).VerifyHeader(header)
}

func VerifyHeaderKV(key string, values ...string) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).VerifyHeaderKV(key, values...)
}

func VerifyHost(host any) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).VerifyHost(host)
}

func VerifyBody(expectedBody []byte) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).VerifyBody(expectedBody)
}

func VerifyJSON(expectedJSON string) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).VerifyJSON(expectedJSON)
}

func VerifyJSONRepresenting(object any) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).VerifyJSONRepresenting(object)
}

func VerifyForm(values url.Values) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).VerifyForm(values)
}

func VerifyFormKV(key string, values ...string) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).VerifyFormKV(key, values...)
}

func VerifyFormFile(key string, filename any, contents any) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).VerifyFormFile(key, filename, contents)
}

func VerifyProtoRepresenting(expected protoiface.MessageV1) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).VerifyProtoRepresenting(expected)
}

func RespondWith(statusCode int, body any, optionalHeader ...http.Header) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).RespondWith(statusCode, body, optionalHeader...)
}

func RespondWithPtr(statusCode *int, body any, optionalHeader ...http.Header) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).RespondWithPtr(statusCode, body, optionalHeader...)
}

func RespondWithJSONEncoded(statusCode int, object any, optionalHeader ...http.Header) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).RespondWithJSONEncoded(statusCode, object, optionalHeader...)
}

func RespondWithJSONEncodedPtr(statusCode *int, object any, optionalHeader ...http.Header) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).RespondWithJSONEncodedPtr(statusCode, object, optionalHeader...)
}

func RespondWithProto(statusCode int, message protoadapt.MessageV1, optionalHeader ...http.Header) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).RespondWithProto(statusCode, message, optionalHeader...)
}

// OrderedHandlers returns a handler that dispatches successive requests to the passed-in handlers in turn:
// the first request goes to handlers[0], the second to handlers[1], and so on.
// It is intended for use with Server.RouteToHandler when a route must respond differently on successive calls.
// (To run several handlers against a single request use CombineHandlers.)
//
// Once exhausted, further requests fail the test, regardless of the server's AllowUnhandledRequests setting.
// The call count lives in the returned handler, so construct a fresh one per spec.
func OrderedHandlers(handlers ...http.HandlerFunc) http.HandlerFunc {
	return NewGHTTPWithGomega(gomega.Default).OrderedHandlers(handlers...)
}
