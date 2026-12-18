// Licensed to Elasticsearch B.V. under one or more contributor
// license agreements. See the NOTICE file distributed with
// this work for additional information regarding copyright
// ownership. Elasticsearch B.V. licenses this file to you under
// the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package request

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/pkg/logp/logptest"

	"github.com/elastic/apm-server/internal/beater/auth"
	"github.com/elastic/apm-server/internal/beater/headers"
)

func TestContext_Reset(t *testing.T) {
	w1 := httptest.NewRecorder()
	w1.WriteHeader(http.StatusServiceUnavailable)
	w2 := httptest.NewRecorder()
	r1 := httptest.NewRequest(http.MethodGet, "/", nil)
	r1.RemoteAddr = "10.1.2.3:4321"
	r1.Header.Set("User-Agent", "ua1")
	r2 := httptest.NewRequest(http.MethodHead, "/new", nil)
	r2.RemoteAddr = "10.1.2.3:1234"
	r2.Header.Set("User-Agent", "ua2")
	r2.Header.Set("X-Forwarded-For", "192.168.0.1")

	var multipartBuf bytes.Buffer
	multipartWriter := multipart.NewWriter(&multipartBuf)
	fw, err := multipartWriter.CreateFormFile("a_file", "filename.txt")
	require.NoError(t, err)
	fw.Write([]byte("abc"))
	err = multipartWriter.Close()
	require.NoError(t, err)

	multipartReader := multipart.NewReader(&multipartBuf, multipartWriter.Boundary())
	form, err := multipartReader.ReadForm(0) // always write to /tmp
	require.NoError(t, err)
	r1.MultipartForm = form

	// Check that a temp file was written.
	require.Len(t, form.File["a_file"], 1)
	formFile, err := form.File["a_file"][0].Open()
	require.NoError(t, err)
	formTempFile := formFile.(*os.File)
	formTempFilename := formTempFile.Name()
	formFile.Close()

	before := time.Now()
	c := Context{
		Request: r1, ResponseWriter: w1,
		Logger: logptest.NewTestingLogger(t, ""),
		Result: Result{
			StatusCode: http.StatusServiceUnavailable,
			Err:        errors.New("foo"),
			Stacktrace: "bar",
		},
	}
	c.Reset(w2, r2)

	// Resetting the context should have removed r1's temporary form file.
	_, err = os.Stat(formTempFilename)
	require.True(t, os.IsNotExist(err))

	// use reflection to ensure all fields of `context` are tested
	cType := reflect.TypeFor[Context]()
	cVal := reflect.ValueOf(c)
	for i := 0; i < cVal.NumField(); i++ {
		switch name := cType.Field(i).Name; name {
		case "Request":
			assert.Equal(t, r2, cVal.Field(i).Interface())
		case "Authentication":
			assert.Equal(t, auth.AuthenticationDetails{}, cVal.Field(i).Interface())
		case "ResponseWriter":
			assert.Equal(t, w2, c.ResponseWriter)
		case "writeAttempts":
			assert.Equal(t, 0, c.writeAttempts)
		case "Result":
			assertResultIsEmpty(t, cVal.Field(i).Interface().(Result))
		case "SourceIP":
			assert.Equal(t, netip.MustParseAddr("192.168.0.1"), cVal.Field(i).Interface())
		case "SourcePort":
			assert.Equal(t, 0, cVal.Field(i).Interface())
		case "ClientIP":
			assert.Equal(t, netip.MustParseAddr("192.168.0.1"), cVal.Field(i).Interface())
		case "ClientPort":
			assert.Equal(t, 0, cVal.Field(i).Interface())
		case "SourceNATIP":
			assert.Equal(t, netip.MustParseAddr("10.1.2.3"), cVal.Field(i).Interface())
		case "UserAgent":
			assert.Equal(t, "ua2", cVal.Field(i).Interface())
		case "Timestamp":
			timestamp := cVal.Field(i).Interface().(time.Time)
			assert.False(t, timestamp.Before(before))
		case "compressedRequestReadCloser":
			assert.Zero(t, c.compressedRequestReadCloser)
		case "countingReadCloser":
			assert.Zero(t, c.countingReadCloser)
		case "zlibReader":
			assert.Nil(t, c.zlibReader)
		case "gzipReader":
			assert.Nil(t, c.gzipReader)
		case "compressedBodyReader":
			assert.Nil(t, c.compressedBodyReader)
		default:
			assert.Empty(t, cVal.Field(i).Interface(), cType.Field(i).Name)
		}
	}
}

func BenchmarkContextReset(b *testing.B) {
	testCases := map[string]struct {
		header     http.Header
		remoteAddr string
	}{
		"Remote Addr ipv4": {
			remoteAddr: "10.1.2.3:4321",
		},
		"Remote Addr ipv6": {
			remoteAddr: "2001:0db8:85a3:0000:0000:8a2e:0370:7334",
		},
		"X-Forwarded-For ipv4": {
			header: http.Header{
				"X-Forwarded-For": []string{"192.168.0.1"},
			},
			remoteAddr: "10.1.2.3",
		},
		"X-Forwarded-For ipv6": {
			header: http.Header{
				"X-Forwarded-For": []string{"2001:0db8:85a3:0000:0000:8a2e:0370:7334"},
			},
			remoteAddr: "10.1.2.3",
		},
		"Forwarded ipv4": {
			header: http.Header{
				"Forwarded": []string{"for=192.0.2.60;proto=http;by=203.0.113.43"},
			},
			remoteAddr: "10.1.2.3",
		},
		"Forwarded ipv6": {
			header: http.Header{
				"Forwarded": []string{"For=\"[2001:db8:cafe::17]:4711\""},
			},
			remoteAddr: "10.1.2.3",
		},
		"X-Real-IP ipv4": {
			header: http.Header{
				"X-Real-Ip": []string{"192.168.0.1"},
			},
			remoteAddr: "10.1.2.3",
		},
		"X-Real-IP ipv6": {
			header: http.Header{
				"X-Real-Ip": []string{"2001:0db8:85a3:0000:0000:8a2e:0370:7334"},
			},
			remoteAddr: "10.1.2.3",
		},
	}

	for k, v := range testCases {
		w := httptest.NewRecorder()
		w.WriteHeader(http.StatusOK)

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = v.remoteAddr
		r.Header = v.header

		l := logptest.NewTestingLogger(b, "")
		err := errors.New("foo")

		b.Run(k, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				c := Context{
					Request:        r,
					ResponseWriter: w,
					Logger:         l,
					Result: Result{
						StatusCode: http.StatusOK,
						Err:        err,
						Stacktrace: "bar",
					},
				}

				c.Reset(w, r)
			}
		})
	}
}

func TestContextResetContentEncoding(t *testing.T) {
	test := func(
		name string,
		contentEncoding string,
		body io.Reader,
		expectedBody string,
		expectedContentEncoding string,
	) {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			w.WriteHeader(http.StatusOK)

			r := httptest.NewRequest(http.MethodGet, "/", body)
			if contentEncoding != "" {
				r.Header.Set("Content-Encoding", contentEncoding)
			}

			c := Context{
				Request:        r,
				ResponseWriter: w,
				Result:         Result{StatusCode: http.StatusOK},
			}

			c.Reset(w, r)
			assertReaderContents(t, expectedBody, c.Request.Body)
		})
	}

	gzipCompressed := gzipCompressString("contents")
	deflateCompressed := zlibCompressString("contents")

	test("empty", "", nil, "", "")
	test("uncompressed", "", strings.NewReader("contents"), "contents", "")
	test("gzip", "gzip", bytes.NewReader(gzipCompressed), "contents", "gzip")
	test("gzip_sniff", "", bytes.NewReader(gzipCompressed), "contents", "gzip")
	test("deflate", "deflate", bytes.NewReader(deflateCompressed), "contents", "deflate")
	test("deflate_sniff", "", bytes.NewReader(deflateCompressed), "contents", "deflate")
}

func TestContextResetContentEncodingErrorsAndReuse(t *testing.T) {
	gzipCompressed := gzipCompressString("hello gzip payload")
	deflateCompressed := zlibCompressString("hello deflate payload")

	t.Run("reuse_and_error_recovery", func(t *testing.T) {
		var c Context

		// First valid request initializes the pooled readers.
		for _, tc := range []struct {
			encoding string
			body     []byte
			want     string
		}{
			{"gzip", gzipCompressed, "hello gzip payload"},
			{"deflate", deflateCompressed, "hello deflate payload"},
		} {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(tc.body))
			r.Header.Set("Content-Encoding", tc.encoding)
			c.Reset(w, r)
			require.NoError(t, c.Result.Err)
			assertReaderContents(t, tc.want, c.Request.Body)
		}

		// Invalid headers must return stdlib-compatible sentinel errors.
		for _, tc := range []struct {
			encoding string
			wantErr  error
		}{
			{"gzip", gzip.ErrHeader},
			{"deflate", zlib.ErrHeader},
		} {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("not-compressed-data"))
			r.Header.Set("Content-Encoding", tc.encoding)
			c.Reset(w, r)
			assert.ErrorIs(t, c.Result.Err, tc.wantErr)
			assert.Equal(t, "data decoding error: "+tc.wantErr.Error(), c.Result.Err.Error())
		}

		// Subsequent valid requests must still succeed with the pooled readers.
		for _, tc := range []struct {
			encoding string
			body     []byte
			want     string
		}{
			{"gzip", gzipCompressed, "hello gzip payload"},
			{"deflate", deflateCompressed, "hello deflate payload"},
		} {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(tc.body))
			r.Header.Set("Content-Encoding", tc.encoding)
			c.Reset(w, r)
			require.NoError(t, c.Result.Err)
			assertReaderContents(t, tc.want, c.Request.Body)
		}
	})

	t.Run("multistream_gzip", func(t *testing.T) {
		var combined []byte
		combined = append(combined, gzipCompressString("part1-")...)
		combined = append(combined, gzipCompressString("part2")...)

		var c Context
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(combined))
		r.Header.Set("Content-Encoding", "gzip")
		c.Reset(w, r)
		require.NoError(t, c.Result.Err)
		assertReaderContents(t, "part1-part2", c.Request.Body)
	})

	t.Run("invalid_checksum", func(t *testing.T) {
		for _, tc := range []struct {
			encoding string
			body     []byte
			wantErr  error
		}{
			{"gzip", append([]byte(nil), gzipCompressed...), gzip.ErrChecksum},
			{"deflate", append([]byte(nil), deflateCompressed...), zlib.ErrChecksum},
		} {
			// Flip a byte in the trailing checksum.
			tc.body[len(tc.body)-1] ^= 0xff
			var c Context
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(tc.body))
			r.Header.Set("Content-Encoding", tc.encoding)
			c.Reset(w, r)
			require.NoError(t, c.Result.Err)
			_, err := io.ReadAll(c.Request.Body)
			assert.ErrorIs(t, err, tc.wantErr)
		}
	})
}

func TestContextResetReleasesRequestBody(t *testing.T) {
	gzipCompressed := gzipCompressString("contents")
	deflateCompressed := zlibCompressString("contents")

	for _, tc := range []struct {
		name            string
		contentEncoding string
		body            []byte
	}{
		{name: "uncompressed", body: []byte("contents")},
		{name: "gzip", contentEncoding: "gzip", body: gzipCompressed},
		{name: "gzip_sniff", body: gzipCompressed},
		{name: "deflate", contentEncoding: "deflate", body: deflateCompressed},
		{name: "deflate_sniff", body: deflateCompressed},
	} {
		// handle serves a request with the test case's body, and returns
		// a weak pointer to that body. It is a separate function so that
		// no reference to the body is left on the caller's stack.
		handle := func(t *testing.T, c *Context) weak.Pointer[trackedBody] {
			body := &trackedBody{Reader: bytes.NewReader(tc.body)}
			r := httptest.NewRequest(http.MethodPost, "/", body)
			// With a known content length the decoders read
			// directly from the request body.
			r.ContentLength = int64(len(tc.body))
			if tc.contentEncoding != "" {
				r.Header.Set("Content-Encoding", tc.contentEncoding)
			}
			c.Reset(httptest.NewRecorder(), r)
			assertReaderContents(t, "contents", c.Request.Body)
			return weak.Make(body)
		}

		for _, next := range []struct {
			name  string
			reset func(c *Context)
		}{
			{name: "cleared", reset: func(c *Context) {
				c.Reset(nil, nil)
			}},
			{name: "reused_uncompressed", reset: func(c *Context) {
				r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("contents"))
				c.Reset(httptest.NewRecorder(), r)
			}},
		} {
			t.Run(tc.name+"/"+next.name, func(t *testing.T) {
				c := NewContext()
				body := handle(t, c)
				next.reset(c)

				runtime.GC()
				assert.Nil(t, body.Value(), "request body is still reachable after Reset")
				runtime.KeepAlive(c)
			})
		}
	}
}

// trackedBody is a request body with its own allocation,
// so that its reachability can be observed with a weak pointer.
type trackedBody struct {
	io.Reader
}

func (*trackedBody) Close() error { return nil }

func TestContextRequestBodyBytes(t *testing.T) {
	t.Run("no_body", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		c := Context{Request: r, ResponseWriter: w}
		c.Reset(w, r)
		assert.Equal(t, int64(0), c.RequestBodyBytes())
	})

	t.Run("client_specified_content_length", func(t *testing.T) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/", strings.NewReader("contents"))
		c := Context{Request: r, ResponseWriter: w}
		c.Reset(w, r)
		assert.Equal(t, int64(len("contents")), c.RequestBodyBytes())
	})

	t.Run("unspecified_content_length", func(t *testing.T) {
		w := httptest.NewRecorder()
		compressed := gzipCompressString("contents")
		r := httptest.NewRequest(http.MethodGet, "/", bytes.NewReader(compressed))
		r.ContentLength = -1
		c := Context{Request: r, ResponseWriter: w}
		c.Reset(w, r)
		assertReaderContents(t, "contents", c.Request.Body)
		assert.Equal(t, int64(len(compressed)), c.RequestBodyBytes())
	})
}

func BenchmarkContextResetContentEncoding(b *testing.B) {
	benchmark := func(name string, contentEncoding string, body io.ReadSeeker) {
		w := httptest.NewRecorder()
		w.WriteHeader(http.StatusOK)

		r := httptest.NewRequest(http.MethodGet, "/", body)
		if contentEncoding != "" {
			r.Header.Set("Content-Encoding", contentEncoding)
		}

		c := Context{
			Request:        r,
			ResponseWriter: w,
			Result:         Result{StatusCode: http.StatusOK},
		}

		b.Run(name, func(b *testing.B) {
			var readCloser io.ReadCloser
			if body != nil {
				readCloser = io.NopCloser(body)
			}
			for i := 0; i < b.N; i++ {
				if body != nil {
					body.Seek(0, io.SeekStart)
				}
				r.Body = readCloser
				c.Reset(w, r)
			}
		})
	}

	gzipCompressed := gzipCompressString("contents")
	deflateCompressed := zlibCompressString("contents")

	benchmark("empty", "", nil)
	benchmark("uncompressed", "", strings.NewReader("contents"))
	benchmark("gzip", "gzip", bytes.NewReader(gzipCompressed))
	benchmark("gzip_sniff", "", bytes.NewReader(gzipCompressed))
	benchmark("deflate", "deflate", bytes.NewReader(deflateCompressed))
	benchmark("deflate_sniff", "", bytes.NewReader(deflateCompressed))
}

func BenchmarkContextDecompress(b *testing.B) {
	payloads := []struct {
		name string
		file string
	}{
		{"events_7KB", "events.ndjson"},
		{"heavy_390KB", "heavy.ndjson"},
	}

	for _, p := range payloads {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "intake-v2", p.file))
		require.NoError(b, err)

		gzipCompressed := gzipCompressString(string(raw))
		deflateCompressed := zlibCompressString(string(raw))

		cases := []struct {
			name            string
			contentEncoding string
			compressed      []byte
		}{
			{"gzip", "gzip", gzipCompressed},
			{"gzip_sniff", "", gzipCompressed},
			{"deflate", "deflate", deflateCompressed},
			{"deflate_sniff", "", deflateCompressed},
		}

		for _, tc := range cases {
			b.Run(p.name+"/"+tc.name, func(b *testing.B) {
				w := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodPost, "/intake/v2/events", nil)
				if tc.contentEncoding != "" {
					r.Header.Set("Content-Encoding", tc.contentEncoding)
				}
				r.ContentLength = int64(len(tc.compressed))

				var c Context
				reader := bytes.NewReader(tc.compressed)
				readCloser := io.NopCloser(reader)
				buf := make([]byte, 32*1024)

				b.SetBytes(int64(len(raw)))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					reader.Reset(tc.compressed)
					r.Body = readCloser
					r.ContentLength = int64(len(tc.compressed))
					c.Reset(w, r)
					if c.Result.Err != nil {
						b.Fatal(c.Result.Err)
					}
					for {
						_, err := c.Request.Body.Read(buf)
						if err == io.EOF {
							break
						}
						if err != nil {
							b.Fatal(err)
						}
					}
				}
			})
		}
	}
}

func TestContext_Header(t *testing.T) {
	w := httptest.NewRecorder()
	w.Header().Set(headers.Etag, "abcd")
	w.Header().Set(headers.Bearer, "foo")
	c := Context{ResponseWriter: w}

	h := http.Header{headers.Etag: []string{"abcd"}, headers.Bearer: []string{"foo"}}
	assert.Equal(t, h, c.ResponseWriter.Header())
}

func TestContext_Write(t *testing.T) {

	t.Run("SecondWrite", func(t *testing.T) {
		c, w := mockContextAccept("*/*")
		c.Result = Result{Body: nil, StatusCode: http.StatusAccepted}
		c.WriteResult()
		c.Result = Result{Body: nil, StatusCode: http.StatusBadRequest}
		c.WriteResult()

		testHeaderXContentTypeOptions(t, c)
		assert.Equal(t, http.StatusAccepted, w.Code)
		assert.Empty(t, w.Body.String())
	})

	t.Run("EmptyBody", func(t *testing.T) {
		c, w := mockContextAccept("*/*")
		c.Result = Result{Body: nil, StatusCode: http.StatusAccepted}
		c.WriteResult()

		testHeaderXContentTypeOptions(t, c)
		assert.Equal(t, http.StatusAccepted, w.Code)
		assert.Empty(t, w.Body.String())
	})

	t.Run("WrapStringBodyInMap", func(t *testing.T) {
		c, w := mockContextAccept("")
		body := "bar"
		c.Result = Result{StatusCode: http.StatusBadRequest, Body: body}
		c.WriteResult()

		testHeader(t, c, "text/plain; charset=utf-8")
		assert.Equal(t, `{"error":"bar"}`+"\n", w.Body.String())
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("DoNotWrapStringBody", func(t *testing.T) {
		c, w := mockContextAccept("text/html")
		body := "bar"
		c.Result = Result{StatusCode: http.StatusOK, Body: body}
		c.WriteResult()

		testHeader(t, c, "text/plain; charset=utf-8")
		assert.Equal(t, `bar`+"\n", w.Body.String())
		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("DoNotWrapOtherBodyInMap", func(t *testing.T) {
		c, w := mockContextAccept("application/text")
		body := map[string]any{"xyz": "bar"}
		c.Result = Result{StatusCode: http.StatusBadRequest, Body: body}
		c.WriteResult()

		testHeader(t, c, "text/plain; charset=utf-8")
		assert.Equal(t, `{"xyz":"bar"}`+"\n", w.Body.String())
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("Accept", func(t *testing.T) {
		for name, tc := range map[string]struct {
			acceptHeader                 string
			body                         any
			expectedHeader, expectedBody string
		}{
			"application/json": {
				acceptHeader:   "application/json",
				body:           map[string]any{"xyz": "bar"},
				expectedHeader: "application/json",
				expectedBody: `{
  "xyz": "bar"
}
`,
			},
			"*/*": {
				acceptHeader:   "*/*",
				body:           map[string]any{"xyz": "bar"},
				expectedHeader: "application/json",
				expectedBody: `{
  "xyz": "bar"
}
`,
			},
			"jsonBody": {
				acceptHeader:   "application/text",
				body:           map[string]any{"xyz": "bar"},
				expectedHeader: "text/plain; charset=utf-8",
				expectedBody:   `{"xyz":"bar"}` + "\n",
			},
			"application/text": {
				acceptHeader:   "application/text",
				body:           "foo",
				expectedHeader: "text/plain; charset=utf-8",
				expectedBody:   `foo` + "\n",
			},
			"empty": {
				acceptHeader:   "",
				body:           "foo",
				expectedHeader: "text/plain; charset=utf-8",
				expectedBody:   `foo` + "\n",
			},
		} {
			t.Run(name, func(t *testing.T) {
				c, w := mockContextAccept(tc.acceptHeader)
				c.Result = Result{StatusCode: http.StatusNotModified, Body: tc.body}
				c.WriteResult()

				testHeader(t, c, tc.expectedHeader)
				assert.Equal(t, tc.expectedBody, w.Body.String())
				assert.Equal(t, http.StatusNotModified, w.Code)
			})
		}
	})
}

func testHeaderXContentTypeOptions(t *testing.T, c *Context) {
	assert.Equal(t, "nosniff", c.ResponseWriter.Header().Get(headers.XContentTypeOptions))
}

func testHeader(t *testing.T, c *Context, expected string) {
	assert.Equal(t, expected, c.ResponseWriter.Header().Get(headers.ContentType))
	testHeaderXContentTypeOptions(t, c)
}

func mockContextAccept(accept string) (*Context, *httptest.ResponseRecorder) {
	c := &Context{}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodHead, "/", nil)
	r.Header.Set(headers.Accept, accept)
	c.Reset(w, r)
	return c, w

}

func assertReaderContents(t *testing.T, expected string, r io.Reader) {
	t.Helper()
	contents, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, expected, string(contents))
}

func zlibCompressString(s string) []byte {
	var buf bytes.Buffer
	w, err := zlib.NewWriterLevel(&buf, zlib.BestSpeed)
	if err != nil {
		panic(err)
	}
	compressString(s, w)
	return buf.Bytes()
}

func gzipCompressString(s string) []byte {
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		panic(err)
	}
	compressString(s, w)
	return buf.Bytes()
}

func compressString(s string, w io.WriteCloser) {
	if _, err := w.Write([]byte(s)); err != nil {
		panic(err)
	}
	if err := w.Close(); err != nil {
		panic(err)
	}
}
