package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/emicklei/go-restful/v3"

	"github.com/xbapps/xbvr/pkg/common"
	"github.com/xbapps/xbvr/pkg/models"
	"github.com/xbapps/xbvr/pkg/transcode"
)

func TestParseMbps(t *testing.T) {
	cases := map[string]struct {
		mbps int
		ok   bool
	}{
		"1":    {1, true},
		"20":   {20, true},
		" 200": {200, true},
		"0":    {0, false},
		"201":  {0, false},
		"-5":   {0, false},
		"abc":  {0, false},
		"":     {0, false},
	}
	for param, want := range cases {
		mbps, ok := parseMbps(param)
		if mbps != want.mbps || ok != want.ok {
			t.Errorf("parseMbps(%q) = %d, %v; want %d, %v", param, mbps, ok, want.mbps, want.ok)
		}
	}
}

func TestTranscodeRequestBitrate(t *testing.T) {
	setTranscodeBitrates(t, []int{10, 40})
	cases := []struct {
		query string
		mbps  int
		ok    bool
	}{
		{"", 10, true},
		{"?mbits=35", 35, true},
		{"?mbits=35&bitrate=10", 35, true},
		{"?bitrate=40", 40, true},
		{"?bitrate=20", 0, false},
		{"?mbits=0", 0, false},
		{"?mbits=201", 0, false},
	}
	for _, c := range cases {
		req := restful.NewRequest(httptest.NewRequest(http.MethodGet, "/api/dms/transcode/1"+c.query, nil))
		mbps, ok := transcodeRequestBitrate(req)
		if mbps != c.mbps || ok != c.ok {
			t.Errorf("query %q: transcodeRequestBitrate = %d, %v; want %d, %v", c.query, mbps, ok, c.mbps, c.ok)
		}
	}
}

func TestRangeNeedsTotal(t *testing.T) {
	cases := map[string]bool{
		"":               false,
		"bytes=0-":       false,
		"bytes=0-999":    false,
		"bytes=100-":     true,
		"bytes=-100":     true,
		"bytes=100-200":  true,
		"items=100-":     false,
		"bytes=0-1, 5-9": false,
		"bytes=5-9, 0-1": true,
	}
	for header, want := range cases {
		if got := rangeNeedsTotal(header); got != want {
			t.Errorf("rangeNeedsTotal(%q) = %v, want %v", header, got, want)
		}
	}
}

func TestTranscodeDownloadName(t *testing.T) {
	file := models.File{ID: 7, Filename: "Scene Title.mp4"}
	if got := transcodeDownloadName(file, "h264", 20); got != "Scene Title-h264-20mbps.mp4" {
		t.Errorf("name = %q", got)
	}
	file.Filename = "bad\x01name.mkv"
	if got := transcodeDownloadName(file, "hevc", 40); got != "bad name-hevc-40mbps.mp4" {
		t.Errorf("sanitised name = %q", got)
	}
	file.Filename = ".mp4"
	if got := transcodeDownloadName(file, "av1", 10); got != "file-7-av1-10mbps.mp4" {
		t.Errorf("fallback name = %q", got)
	}
}

func TestTranscodeDownloadKeyIdentifiesSourceAndEncoding(t *testing.T) {
	info, err := os.Stat("dms_download.go")
	if err != nil {
		t.Fatal(err)
	}
	file := models.File{ID: 7, Path: "/videos", Filename: "scene.mp4", VideoDuration: 1800}
	opts := transcodeOptionsForTest(20)
	base := transcodeDownloadKey(file, info, "h264", opts)
	if base != transcodeDownloadKey(file, info, "h264", opts) {
		t.Fatal("the same request should have the same key")
	}
	changes := map[string]string{
		"codec":   transcodeDownloadKey(file, info, "hevc", opts),
		"bitrate": transcodeDownloadKey(file, info, "h264", transcodeOptionsForTest(40)),
	}
	for name, key := range changes {
		if key == base {
			t.Errorf("changing the %s should change the key", name)
		}
	}
	file.VideoDuration = 1801
	if transcodeDownloadKey(file, info, "h264", opts) == base {
		t.Error("changing the source duration should change the key")
	}
}

func transcodeOptionsForTest(bitrate int) transcode.Options {
	opts := transcodeOptions(bitrate)
	opts.Quality = true
	return opts
}

func TestServeTranscodeDownloadSupportsRanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "download.mp4")
	if err := os.WriteFile(path, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/dms/transcode/1?mode=quality", nil)
	req.Header.Set("Range", "bytes=4-7")
	if !serveTranscodeDownload(restful.NewRequest(req), restful.NewResponse(rec), path, "scene.mp4", `attachment; filename="scene.mp4"`) {
		t.Fatal("the file exists, so it should be served")
	}
	resp := rec.Result()
	if resp.StatusCode != http.StatusPartialContent {
		t.Errorf("status = %d, want 206", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Range"); got != "bytes 4-7/10" {
		t.Errorf("Content-Range = %q", got)
	}
	if got := resp.Header.Get("Content-Length"); got != "4" {
		t.Errorf("Content-Length = %q", got)
	}
	if got := resp.Header.Get("Content-Disposition"); got != `attachment; filename="scene.mp4"` {
		t.Errorf("Content-Disposition = %q", got)
	}
	if got := rec.Body.String(); got != "4567" {
		t.Errorf("body = %q", got)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/dms/transcode/1?mode=quality", nil)
	serveTranscodeDownload(restful.NewRequest(req), restful.NewResponse(rec), path, "scene.mp4", `attachment; filename="scene.mp4"`)
	if rec.Code != http.StatusOK || rec.Body.String() != "0123456789" {
		t.Errorf("full response = %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Errorf("Accept-Ranges = %q", got)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodHead, "/api/dms/transcode/1?mode=quality", nil)
	serveTranscodeDownload(restful.NewRequest(req), restful.NewResponse(rec), path, "scene.mp4", `attachment; filename="scene.mp4"`)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Length") != "10" || rec.Body.Len() != 0 {
		t.Errorf("HEAD response = %d length %q body %d bytes", rec.Code, rec.Header().Get("Content-Length"), rec.Body.Len())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/dms/transcode/1?mode=quality", nil)
	if serveTranscodeDownload(restful.NewRequest(req), restful.NewResponse(rec), filepath.Join(t.TempDir(), "missing.mp4"), "scene.mp4", "attachment") {
		t.Error("a missing file should not be served")
	}
	if rec.Body.Len() != 0 {
		t.Error("a missing file should not write a response")
	}
}

func TestCopyGrowingDownloadFollowsTheEncoder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "part")
	out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	partial, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer partial.Close()
	job := &transcodeDownloadJob{done: make(chan struct{})}
	go func() {
		_, _ = out.Write([]byte("first "))
		time.Sleep(30 * time.Millisecond)
		_, _ = out.Write([]byte("second"))
		_ = out.Close()
		close(job.done)
	}()

	var buf bytes.Buffer
	sent, err := copyGrowingDownload(context.Background(), &buf, partial, job)
	if err != nil {
		t.Fatal(err)
	}
	if sent != 12 || buf.String() != "first second" {
		t.Errorf("sent %d bytes %q, want 12 bytes %q", sent, buf.String(), "first second")
	}
}

func TestCopyGrowingDownloadReportsEncodeFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "part")
	if err := os.WriteFile(path, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	partial, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer partial.Close()
	job := &transcodeDownloadJob{done: make(chan struct{})}
	job.err = errors.New("encoder failed")
	close(job.done)

	var buf bytes.Buffer
	if _, err := copyGrowingDownload(context.Background(), &buf, partial, job); err == nil || !strings.Contains(err.Error(), "encoder failed") {
		t.Errorf("err = %v, want the encode failure", err)
	}
}

func TestCopyGrowingDownloadStopsWhenTheClientLeaves(t *testing.T) {
	path := filepath.Join(t.TempDir(), "part")
	if err := os.WriteFile(path, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	partial, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer partial.Close()
	job := &transcodeDownloadJob{done: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var buf bytes.Buffer
	_, err = copyGrowingDownload(ctx, &buf, partial, job)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestTranscodeDownloadJobRenamesOnSuccess(t *testing.T) {
	dir := t.TempDir()
	key := "unit-success"
	t.Cleanup(func() {
		transcodeDownloads.mu.Lock()
		delete(transcodeDownloads.jobs, key)
		transcodeDownloads.mu.Unlock()
	})
	part := filepath.Join(dir, key+".part")
	final := filepath.Join(dir, key+".mp4")
	job := startTranscodeDownloadJob(key, part, final, func(job *transcodeDownloadJob) error {
		return os.WriteFile(job.part, []byte("encoded"), 0o644)
	})
	if job == nil {
		t.Fatal("expected a new job")
	}
	select {
	case <-job.done:
	case <-time.After(2 * time.Second):
		t.Fatal("the job did not finish")
	}
	if err := job.result(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(final)
	if err != nil || string(data) != "encoded" {
		t.Errorf("final file = %q, %v", data, err)
	}
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Errorf("part file should be gone, stat err = %v", err)
	}
	if activeTranscodeDownload(key) {
		t.Error("a finished job should no longer be tracked")
	}
}

func TestTranscodeDownloadJobRemovesPartialOnFailure(t *testing.T) {
	dir := t.TempDir()
	key := "unit-failure"
	t.Cleanup(func() {
		transcodeDownloads.mu.Lock()
		delete(transcodeDownloads.jobs, key)
		transcodeDownloads.mu.Unlock()
	})
	part := filepath.Join(dir, key+".part")
	final := filepath.Join(dir, key+".mp4")
	failure := errors.New("encoder failed")
	job := startTranscodeDownloadJob(key, part, final, func(job *transcodeDownloadJob) error {
		if err := os.WriteFile(job.part, []byte("partial"), 0o644); err != nil {
			return err
		}
		return failure
	})
	if job == nil {
		t.Fatal("expected a new job")
	}
	select {
	case <-job.done:
	case <-time.After(2 * time.Second):
		t.Fatal("the job did not finish")
	}
	if !errors.Is(job.result(), failure) {
		t.Errorf("result = %v, want %v", job.result(), failure)
	}
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Errorf("part file should be removed, stat err = %v", err)
	}
	if _, err := os.Stat(final); !os.IsNotExist(err) {
		t.Errorf("a failed encode should not leave a final file, stat err = %v", err)
	}
}

func TestCleanTranscodeDownloadsRemovesInactiveFiles(t *testing.T) {
	saved := common.CacheDir
	common.CacheDir = t.TempDir()
	t.Cleanup(func() { common.CacheDir = saved })

	dir := transcodeDownloadDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-8 * 24 * time.Hour)
	write := func(name string, when time.Time) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
		return path
	}
	oldDone := write("old-done.mp4", old)
	oldPart := write("old-part.part", old)
	activeKey := "unit-active"
	activePart := write(activeKey+".part", old)
	recent := write("recent.mp4", time.Now())

	transcodeDownloads.mu.Lock()
	transcodeDownloads.jobs[activeKey] = &transcodeDownloadJob{done: make(chan struct{})}
	transcodeDownloads.mu.Unlock()
	t.Cleanup(func() {
		transcodeDownloads.mu.Lock()
		delete(transcodeDownloads.jobs, activeKey)
		transcodeDownloads.mu.Unlock()
	})

	cleanTranscodeDownloads()

	for _, path := range []string{oldDone, oldPart} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s should be removed, stat err = %v", filepath.Base(path), err)
		}
	}
	for _, path := range []string{activePart, recent} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s should be kept: %v", filepath.Base(path), err)
		}
	}
}
