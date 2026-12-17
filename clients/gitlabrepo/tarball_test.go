// Copyright 2021 Security Scorecard Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gitlabrepo

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	gitlab "gitlab.com/gitlab-org/api/client-go"
)

type listfileTest struct {
	predicate func(string) (bool, error)
	err       error
	outcome   []string
}

type getcontentTest struct {
	err      error
	filename string
	output   []byte
}

func isSortedString(x, y string) bool {
	return x < y
}

func setup(inputFile string) (tarballHandler, error) {
	tempDir, err := os.MkdirTemp("", repoDir)
	if err != nil {
		return tarballHandler{}, fmt.Errorf("test failed to create TempDir: %w", err)
	}
	tempFile, err := os.CreateTemp(tempDir, repoFilename)
	if err != nil {
		return tarballHandler{}, fmt.Errorf("test failed to create TempFile: %w", err)
	}
	testFile, err := os.OpenFile(inputFile, os.O_RDONLY, 0o644)
	if err != nil {
		return tarballHandler{}, fmt.Errorf("unable to open testfile: %w", err)
	}
	if _, err := io.Copy(tempFile, testFile); err != nil {
		return tarballHandler{}, fmt.Errorf("unable to do io.Copy: %w", err)
	}
	tarballHandler := tarballHandler{
		tempDir:     tempDir,
		tempTarFile: tempFile.Name(),
		once:        new(sync.Once),
	}
	tarballHandler.once.Do(func() {
		// We don't want to run the code in tarballHandler.setup(), so if we execute tarballHandler.once.Do() right
		// here, it won't get executed later when setup() is called.
	})
	return tarballHandler, nil
}

//nolint:gocognit
func TestExtractTarball(t *testing.T) {
	t.Parallel()
	testcases := []struct {
		name            string
		inputFile       string
		listfileTests   []listfileTest
		getcontentTests []getcontentTest
	}{
		{
			name:      "Basic",
			inputFile: "testdata/basic.tar.gz",
			listfileTests: []listfileTest{
				{
					// Returns all files in the tarball.
					predicate: func(string) (bool, error) { return true, nil },
					outcome:   []string{"file0", "dir1/file1", "dir1/dir2/file2"},
				},
				{
					// Skips all files inside `dir1/dir2` directory.
					predicate: func(fn string) (bool, error) { return !strings.HasPrefix(fn, "dir1/dir2"), nil },
					outcome:   []string{"file0", "dir1/file1"},
				},
				{
					// Skips all files.
					predicate: func(fn string) (bool, error) { return false, nil },
					outcome:   []string{},
				},
			},
			getcontentTests: []getcontentTest{
				{
					filename: "file0",
					output:   []byte("content0\n"),
				},
				{
					filename: "dir1/file1",
					output:   []byte("content1\n"),
				},
				{
					filename: "dir1/dir2/file2",
					output:   []byte("content2\n"),
				},
				{
					filename: "does/not/exist",
					err:      os.ErrNotExist,
				},
			},
		},
	}

	for _, testcase := range testcases {
		t.Run(testcase.name, func(t *testing.T) {
			t.Parallel()

			// Setup
			handler, err := setup(testcase.inputFile)
			if err != nil {
				t.Fatalf("test setup failed: %v", err)
			}

			// Extract tarball.
			if err := handler.extractTarball(); err != nil {
				t.Fatalf("test failed: %v", err)
			}

			// Test ListFiles API.
			for _, listfiletest := range testcase.listfileTests {
				matchedFiles, err := handler.listFiles(listfiletest.predicate)
				if !errors.Is(err, listfiletest.err) {
					t.Errorf("test failed: expected - %v, got - %v", listfiletest.err, err)
					continue
				}
				if !cmp.Equal(listfiletest.outcome,
					matchedFiles,
					cmpopts.SortSlices(isSortedString)) {
					t.Errorf("test failed: expected - %q, got - %q", listfiletest.outcome, matchedFiles)
				}
			}

			// Test GetFileContent API.
			for _, getcontenttest := range testcase.getcontentTests {
				f, err := handler.getFile(getcontenttest.filename)
				if getcontenttest.err != nil && !errors.Is(err, getcontenttest.err) {
					t.Errorf("test failed: expected - %v, got - %v", getcontenttest.err, err)
				}
				if getcontenttest.err == nil {
					content, err := io.ReadAll(f)
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					if !cmp.Equal(getcontenttest.output, content) {
						t.Errorf("test failed: expected - %s, got - %s", string(getcontenttest.output), string(content))
					}
				}
			}

			// Test that files get deleted.
			if err := handler.cleanup(); err != nil {
				t.Errorf("test failed: %v", err)
			}
			if _, err := os.Stat(handler.tempDir); !os.IsNotExist(err) {
				t.Errorf("%v", err)
			}
			if len(handler.files) != 0 {
				t.Error("client.files not cleaned up!")
			}
		})
	}
}

type archiveHTTPFixture struct {
	archiveBody   []byte
	lintBody      []byte
	archiveStatus int
	lintStatus    int
	lintCalls     atomic.Int32
}

func (f *archiveHTTPFixture) serveHTTP(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	switch r.URL.Path {
	case "/api/v4/projects/42/repository/archive.tar.gz":
		w.WriteHeader(f.archiveStatus)
		if _, err := w.Write(f.archiveBody); err != nil {
			t.Errorf("writing archive fixture response: %v", err)
		}
	case "/api/v4/projects/42/ci/lint":
		f.lintCalls.Add(1)
		w.WriteHeader(f.lintStatus)
		if _, err := w.Write(f.lintBody); err != nil {
			t.Errorf("writing CI lint fixture response: %v", err)
		}
	default:
		http.NotFound(w, r)
	}
}

type archiveHTTPTransport struct {
	target    *url.URL
	transport *http.Transport
}

func (t archiveHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rewritten := req.Clone(req.Context())
	u := *t.target
	u.Path = req.URL.Path
	u.RawQuery = req.URL.RawQuery
	rewritten.URL = &u
	rewritten.Host = u.Host
	return t.transport.RoundTrip(rewritten)
}

func newArchiveHTTPFixture(t *testing.T, fixture *archiveHTTPFixture) string {
	t.Helper()
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	t.Setenv("GL_HOST", "")
	t.Setenv("GITLAB_AUTH_TOKEN", "")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.serveHTTP(t, w, r)
	}))
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: nil}
	previousClient := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: archiveHTTPTransport{target: target, transport: transport}}
	t.Cleanup(func() {
		http.DefaultClient = previousClient
		transport.CloseIdleConnections()
	})
	return tmpDir
}

func newArchiveHTTPHandler(t *testing.T) *tarballHandler {
	t.Helper()
	handler := &tarballHandler{}
	handler.init(t.Context(), &Repo{host: "gitlab.com"}, &gitlab.Project{ID: 42}, "fixture-sha")
	t.Cleanup(func() {
		if err := handler.cleanup(); err != nil {
			t.Errorf("handler cleanup failed: %v", err)
		}
	})
	return handler
}

func syntheticTarball(t *testing.T) []byte {
	t.Helper()
	const content = "synthetic archive fixture\n"
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name:     "fixture-repo/README.md",
		Mode:     0o644,
		Size:     int64(len(content)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(tw, content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func syntheticLintResponse(yaml string) []byte {
	return []byte(fmt.Sprintf(`{"merged_yaml":%q,"errors":[],"warnings":[],"valid":true}`, yaml))
}

//nolint:paralleltest // temporarily replaces http.DefaultClient with a local fixture transport
func TestGetTarballHTTPFailuresPropagate(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			fixture := &archiveHTTPFixture{
				archiveStatus: status,
				archiveBody:   []byte("synthetic HTTP error response"),
				lintStatus:    http.StatusOK,
				lintBody:      syntheticLintResponse("workflow: {}\n"),
			}
			tmpDir := newArchiveHTTPFixture(t, fixture)
			handler := newArchiveHTTPHandler(t)
			if err := handler.setup(); err == nil || !strings.Contains(err.Error(), fmt.Sprint(status)) {
				t.Fatalf("expected HTTP %d error, got %v", status, err)
			}
			if calls := fixture.lintCalls.Load(); calls != 0 {
				t.Errorf("CI lint called %d times after archive HTTP %d; want 0", calls, status)
			}
			if handler.tempDir != "" {
				t.Errorf("failed archive request recorded temp dir %q", handler.tempDir)
			}
			entries, err := os.ReadDir(tmpDir)
			if err != nil {
				t.Fatalf("reading fixture temp dir: %v", err)
			}
			if len(entries) != 0 {
				t.Errorf("failed archive request left temporary files: %v", entries)
			}
		})
	}
}

//nolint:paralleltest // temporarily replaces http.DefaultClient with a local fixture transport
func TestGetTarballSuccessfulRetrieval(t *testing.T) {
	fixture := &archiveHTTPFixture{
		archiveStatus: http.StatusOK,
		archiveBody:   syntheticTarball(t),
		lintStatus:    http.StatusOK,
		lintBody:      syntheticLintResponse("workflow: {}\n"),
	}
	newArchiveHTTPFixture(t, fixture)
	handler := newArchiveHTTPHandler(t)
	if err := handler.setup(); err != nil {
		t.Fatalf("setup failed for valid archive: %v", err)
	}
	f, err := handler.getFile("README.md")
	if err != nil {
		t.Fatalf("getFile failed: %v", err)
	}
	content, err := io.ReadAll(f)
	if closeErr := f.Close(); closeErr != nil {
		t.Errorf("closing extracted file: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("reading extracted file: %v", err)
	}
	if string(content) != "synthetic archive fixture\n" {
		t.Errorf("extracted content = %q, want synthetic archive fixture", content)
	}
	if calls := fixture.lintCalls.Load(); calls != 1 {
		t.Errorf("CI lint called %d times; want 1", calls)
	}
}

//nolint:paralleltest // temporarily replaces http.DefaultClient with a local fixture transport
func TestGetTarballEmptyRepositoryBehavior(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			fixture := &archiveHTTPFixture{
				archiveStatus: status,
				archiveBody:   []byte("synthetic not-found response"),
				lintStatus:    http.StatusOK,
				lintBody:      syntheticLintResponse("workflow: {}\n"),
			}
			tmpDir := newArchiveHTTPFixture(t, fixture)
			handler := newArchiveHTTPHandler(t)
			if err := handler.setup(); err != nil {
				t.Fatalf("HTTP %d empty-repository behavior changed: %v", status, err)
			}
			if len(handler.files) != 0 {
				t.Errorf("empty repository produced files: %v", handler.files)
			}
			if calls := fixture.lintCalls.Load(); calls != 0 {
				t.Errorf("CI lint called %d times after archive HTTP %d; want 0", calls, status)
			}
			entries, err := os.ReadDir(tmpDir)
			if err != nil {
				t.Fatalf("reading fixture temp dir: %v", err)
			}
			if len(entries) != 0 {
				t.Errorf("empty repository request left temporary files: %v", entries)
			}
		})
	}
}

//nolint:paralleltest // temporarily replaces http.DefaultClient with a local fixture transport
func TestGetTarballCILintStatusCompatibility(t *testing.T) {
	tests := []struct {
		name      string
		wantYAML  string
		status    int
		wantFiles bool
	}{
		{name: "forbidden response body is still consumed", status: http.StatusForbidden, wantFiles: true, wantYAML: "workflow: {}\n"},
		{name: "not found remains a skipped result", status: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := &archiveHTTPFixture{
				archiveStatus: http.StatusOK,
				archiveBody:   syntheticTarball(t),
				lintStatus:    tt.status,
				lintBody:      syntheticLintResponse("workflow: {}\n"),
			}
			newArchiveHTTPFixture(t, fixture)
			handler := newArchiveHTTPHandler(t)
			if err := handler.setup(); err != nil {
				t.Fatalf("CI lint HTTP %d behavior changed: %v", tt.status, err)
			}
			if calls := fixture.lintCalls.Load(); calls != 1 {
				t.Errorf("CI lint called %d times; want 1", calls)
			}
			if !tt.wantFiles {
				if len(handler.files) != 0 {
					t.Errorf("HTTP %d lint response produced files: %v", tt.status, handler.files)
				}
				return
			}

			f, err := handler.getFile("gitlabscorecard_flattened_ci.yaml")
			if err != nil {
				t.Fatalf("reading flattened CI YAML: %v", err)
			}
			content, err := io.ReadAll(f)
			if closeErr := f.Close(); closeErr != nil {
				t.Errorf("closing flattened CI YAML: %v", closeErr)
			}
			if err != nil {
				t.Fatalf("reading flattened CI YAML: %v", err)
			}
			if string(content) != tt.wantYAML {
				t.Errorf("flattened CI YAML = %q, want %q", content, tt.wantYAML)
			}
		})
	}
}
