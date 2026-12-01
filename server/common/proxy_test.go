package common

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	internalnet "github.com/OpenListTeam/OpenList/v4/internal/net"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

func TestProxyTransparentResponseUsesConsistentETag(t *testing.T) {
	const content = "backup content"
	for _, tt := range []struct {
		name         string
		method       string
		rangeHeader  string
		upstreamETag string
		status       int
		body         string
	}{
		{name: "GET replaces strong upstream ETag", method: http.MethodGet, upstreamETag: `"c5bb8-661009fa5ece0"`, status: http.StatusOK, body: content},
		{name: "HEAD replaces weak upstream ETag", method: http.MethodHead, upstreamETag: `W/"c5bb8-661009fa5ece0"`, status: http.StatusOK},
		{name: "range replaces weak upstream ETag", method: http.MethodGet, rangeHeader: "bytes=0-0", upstreamETag: `W/"c5bb8-661009fa5ece0"`, status: http.StatusPartialContent, body: content[:1]},
	} {
		t.Run(tt.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("Range"); got != tt.rangeHeader {
					t.Errorf("upstream Range = %q, want %q", got, tt.rangeHeader)
				}
				w.Header().Set("ETag", tt.upstreamETag)
				if tt.rangeHeader != "" {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", len(content)))
				}
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			t.Cleanup(upstream.Close)

			file := &model.Object{Name: "magpie.magpie-backup", Size: int64(len(content)), Modified: time.Unix(1700000000, 0)}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(tt.method, "/dav/magpie/magpie.magpie-backup", nil)
			if tt.rangeHeader != "" {
				request.Header.Set("Range", tt.rangeHeader)
			}
			if err := Proxy(recorder, request, &model.Link{URL: upstream.URL}, file); err != nil {
				t.Fatalf("Proxy() error = %v", err)
			}
			if got := recorder.Code; got != tt.status {
				t.Fatalf("status code = %d, want %d", got, tt.status)
			}
			wantETag := GetEtag(file, file.GetSize())
			if got := recorder.Header().Get("ETag"); got != wantETag {
				t.Fatalf("ETag = %q, want OpenList ETag %q", got, wantETag)
			}
			if got := recorder.Body.String(); got != tt.body {
				t.Errorf("body = %q, want %q", got, tt.body)
			}

			put := httptest.NewRequest(http.MethodPut, "/dav/magpie/magpie.magpie-backup", nil)
			put.Header.Set("If-Match", recorder.Header().Get("ETag"))
			preconditionResponse := httptest.NewRecorder()
			preconditionResponse.Header().Set("ETag", wantETag)
			if done, _ := internalnet.CheckPreconditions(preconditionResponse, put, file.ModTime(), true); done {
				t.Fatalf("GET ETag failed PUT If-Match with status %d", preconditionResponse.Code)
			}
		})
	}
}

func TestProxyConditionalRequestsUseConsistentETag(t *testing.T) {
	const content = "backup content"
	const upstreamETag = `"c5bb8-661009fa5ece0"`
	var upstreamRequests []http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamRequests = append(upstreamRequests, r.Header.Clone())
		w.Header().Set("ETag", upstreamETag)
		_, _ = io.WriteString(w, content)
	}))
	t.Cleanup(upstream.Close)

	file := &model.Object{Name: "magpie.magpie-backup", Size: int64(len(content)), Modified: time.Unix(1700000000, 0)}
	openListETag := GetEtag(file, file.GetSize())
	request := func(header http.Header) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/dav/magpie/magpie.magpie-backup", nil)
		r.Header = header
		w := httptest.NewRecorder()
		if err := Proxy(w, r, &model.Link{URL: upstream.URL}, file); err != nil {
			t.Fatalf("Proxy() error = %v", err)
		}
		return w
	}

	legacy := request(http.Header{"If-None-Match": {upstreamETag}})
	if legacy.Code != http.StatusOK || legacy.Header().Get("ETag") != openListETag {
		t.Fatalf("legacy conditional GET = (%d, %q), want (200, %q)", legacy.Code, legacy.Header().Get("ETag"), openListETag)
	}
	if got := upstreamRequests[0].Get("If-None-Match"); got != "" {
		t.Errorf("legacy upstream ETag was forwarded as If-None-Match: %q", got)
	}

	current := request(http.Header{"If-None-Match": {openListETag}})
	if current.Code != http.StatusNotModified || current.Header().Get("ETag") != openListETag {
		t.Fatalf("current conditional GET = (%d, %q), want (304, %q)", current.Code, current.Header().Get("ETag"), openListETag)
	}
	if len(upstreamRequests) != 1 {
		t.Fatalf("unchanged file reached upstream %d times, want 0 additional requests", len(upstreamRequests)-1)
	}

	stale := request(http.Header{"If-Match": {upstreamETag}})
	if stale.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match status = %d, want 412", stale.Code)
	}
	if len(upstreamRequests) != 1 {
		t.Fatalf("stale If-Match reached upstream %d times, want 0 additional requests", len(upstreamRequests)-1)
	}

	matching := request(http.Header{"If-Match": {openListETag}})
	if matching.Code != http.StatusOK || matching.Header().Get("ETag") != openListETag {
		t.Fatalf("matching If-Match = (%d, %q), want (200, %q)", matching.Code, matching.Header().Get("ETag"), openListETag)
	}
	if len(upstreamRequests) != 2 {
		t.Fatalf("upstream request count = %d, want 2", len(upstreamRequests))
	}
	if got := upstreamRequests[1].Get("If-Match"); got != "" {
		t.Errorf("OpenList ETag was forwarded as upstream If-Match: %q", got)
	}
}

func TestProxyUsesDriverUserAgent(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); got != "S3 Browser" {
			t.Errorf("upstream User-Agent = %q, want %q", got, "S3 Browser")
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)

	file := &model.Object{Name: "backup.json"}
	request := httptest.NewRequest(http.MethodGet, "/dav/backup.json", nil)
	request.Header.Set("User-Agent", "Magpie")
	recorder := httptest.NewRecorder()
	link := &model.Link{URL: upstream.URL, Header: http.Header{"User-Agent": {"S3 Browser"}}}
	if err := Proxy(recorder, request, link, file); err != nil {
		t.Fatalf("Proxy() error = %v", err)
	}
}

func TestProxyOverridesUpstreamContentDisposition(t *testing.T) {
	previousConfig := conf.Conf
	conf.Conf = conf.DefaultConfig("data")
	t.Cleanup(func() {
		conf.Conf = previousConfig
	})

	const content = "archive content"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="download"`)
		w.Header().Set("Content-Type", "application/x-rar-compressed")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, content)
	}))
	t.Cleanup(upstream.Close)

	file := &model.Object{
		Name: "测试文件.rar",
		Size: int64(len(content)),
	}
	link := &model.Link{URL: upstream.URL}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/sd/example", nil)

	err := Proxy(recorder, request, link, file)
	if err != nil {
		t.Fatalf("Proxy() error = %v", err)
	}
	if got, want := recorder.Code, http.StatusOK; got != want {
		t.Fatalf("status code = %d, want %d", got, want)
	}
	if got, want := recorder.Header().Get("Content-Disposition"), utils.GenerateContentDisposition(file.GetName()); got != want {
		t.Errorf("Content-Disposition = %q, want %q", got, want)
	}
	if got, want := recorder.Header().Get("Content-Type"), "application/x-rar-compressed"; got != want {
		t.Errorf("Content-Type = %q, want %q", got, want)
	}
	if got, want := recorder.Body.String(), content; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}
