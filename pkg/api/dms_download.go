package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emicklei/go-restful/v3"

	"github.com/xbapps/xbvr/pkg/common"
	"github.com/xbapps/xbvr/pkg/models"
	"github.com/xbapps/xbvr/pkg/transcode"
)

const (
	// transcodeDownloadRetention is how long a finished or abandoned download file stays in the
	// cache after its last use.
	transcodeDownloadRetention = 7 * 24 * time.Hour
	// transcodeDownloadCleanupInterval is how often old download files are removed.
	transcodeDownloadCleanupInterval = time.Hour
	// transcodeDownloadPoll is how often a request streaming a growing download file looks for
	// more bytes.
	transcodeDownloadPoll   = 100 * time.Millisecond
	transcodeDownloadBuffer = 256 << 10
	// transcodeDownloadVersion changes whenever the quality encode settings change, so a new
	// version never serves a cached file made with different settings.
	transcodeDownloadVersion = "quality-v1"
	// transcodeDownloadHardwareFailureTTL is how long a failure of a hardware encode that had
	// already produced output makes later downloads of the same file start on the CPU.
	transcodeDownloadHardwareFailureTTL = time.Hour
)

// transcodeDownloadDir is where quality download files are cached.
func transcodeDownloadDir() string {
	return filepath.Join(common.CacheDir, "transcode-downloads")
}

// transcodeDownloadKey names one download: the source file and version, the requested encoding
// and the encoder settings that affect the output.
func transcodeDownloadKey(file models.File, info os.FileInfo, codec string, opts transcode.Options) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\n%d\n%s\n%d\n%d\n%.3f\n%s\n%d\n%d\n%d\n",
		transcodeDownloadVersion, file.ID, file.GetPath(), info.Size(), info.ModTime().UnixNano(),
		file.VideoDuration, codec, opts.BitrateMbps, opts.AudioKbps, opts.MaxHeight)
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// transcodeDownloadName is the name the browser saves the download under.
func transcodeDownloadName(file models.File, codec string, bitrate int) string {
	base := filepath.Base(file.Filename)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	base = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, base))
	if base == "" {
		base = fmt.Sprintf("file-%d", file.ID)
	}
	return fmt.Sprintf("%s-%s-%dmbps.mp4", base, codec, bitrate)
}

// contentDispositionAttachment makes the browser save the response under filename.
func contentDispositionAttachment(filename string) string {
	if v := mime.FormatMediaType("attachment", map[string]string{"filename": filename}); v != "" {
		return v
	}
	return `attachment; filename="video.mp4"`
}

// transcodeDownloadJob is one running quality download encode. Bytes are written to part, which
// is renamed to final once the encode finishes. Requests may read part while it grows.
type transcodeDownloadJob struct {
	key   string
	part  string
	final string

	startedCh chan struct{} // closed once an encoder has started
	done      chan struct{} // closed once the encode has finished or failed
	started   sync.Once
	written   atomic.Int64

	mu  sync.Mutex
	err error
}

func (j *transcodeDownloadJob) markStarted() {
	j.started.Do(func() { close(j.startedCh) })
}

// result is the encode's error, valid once done is closed.
func (j *transcodeDownloadJob) result() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.err
}

var transcodeDownloads = struct {
	mu       sync.Mutex
	jobs     map[string]*transcodeDownloadJob
	hwFailed map[string]time.Time
}{
	jobs:     map[string]*transcodeDownloadJob{},
	hwFailed: map[string]time.Time{},
}

// startTranscodeDownloadJob returns the job already encoding key, starts one when there is
// none, or returns nil when the finished file already exists. The encode runs in the
// background, independent of the request that started it.
func startTranscodeDownloadJob(key, part, final string, run func(*transcodeDownloadJob) error) *transcodeDownloadJob {
	transcodeDownloads.mu.Lock()
	if job := transcodeDownloads.jobs[key]; job != nil {
		transcodeDownloads.mu.Unlock()
		return job
	}
	if _, err := os.Stat(final); err == nil {
		transcodeDownloads.mu.Unlock()
		return nil
	}
	job := &transcodeDownloadJob{
		key:       key,
		part:      part,
		final:     final,
		startedCh: make(chan struct{}),
		done:      make(chan struct{}),
	}
	transcodeDownloads.jobs[key] = job
	transcodeDownloads.mu.Unlock()

	go func() {
		err := run(job)
		if err == nil {
			if renameErr := os.Rename(part, final); renameErr != nil {
				err = renameErr
				_ = os.Remove(part)
			}
		} else {
			_ = os.Remove(part)
		}
		job.mu.Lock()
		job.err = err
		job.mu.Unlock()
		transcodeDownloads.mu.Lock()
		if transcodeDownloads.jobs[key] == job {
			delete(transcodeDownloads.jobs, key)
		}
		transcodeDownloads.mu.Unlock()
		close(job.done)
	}()
	return job
}

func activeTranscodeDownload(key string) bool {
	transcodeDownloads.mu.Lock()
	defer transcodeDownloads.mu.Unlock()
	_, ok := transcodeDownloads.jobs[key]
	return ok
}

func hardwareDownloadFailed(key string) bool {
	transcodeDownloads.mu.Lock()
	defer transcodeDownloads.mu.Unlock()
	when, ok := transcodeDownloads.hwFailed[key]
	return ok && time.Since(when) < transcodeDownloadHardwareFailureTTL
}

func markHardwareDownloadFailed(key string) {
	transcodeDownloads.mu.Lock()
	defer transcodeDownloads.mu.Unlock()
	transcodeDownloads.hwFailed[key] = time.Now()
}

// getTranscodeDownload serves mode=quality: a quality encode of the file as a downloadable MP4
// with full byte range support. The file is transcoded once into the cache and reused for
// later requests until it has been inactive for seven days.
func (i DMSResource) getTranscodeDownload(req *restful.Request, resp *restful.Response) {
	file, codec, bitrate, ok := readTranscodeRequest(req, resp)
	if !ok {
		return
	}
	if file.VideoDuration <= 0 {
		resp.WriteHeader(http.StatusNotFound)
		return
	}
	ffmpeg, ok := liveFFmpeg()
	if !ok {
		resp.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	info, err := os.Stat(file.GetPath())
	if err != nil {
		resp.WriteHeader(http.StatusNotFound)
		return
	}
	opts := transcodeOptions(bitrate)
	opts.Quality = true

	startTranscodeDownloadCleanup()
	dir := transcodeDownloadDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Errorf("transcode download %d %s: %v", file.ID, codec, err)
		resp.WriteHeader(http.StatusInternalServerError)
		return
	}
	key := transcodeDownloadKey(file, info, codec, opts)
	part := filepath.Join(dir, key+".part")
	final := filepath.Join(dir, key+".mp4")
	filename := transcodeDownloadName(file, codec, bitrate)
	disposition := contentDispositionAttachment(filename)

	serve := func() bool {
		return serveTranscodeDownload(req, resp, final, filename, disposition)
	}
	start := func() *transcodeDownloadJob {
		return startTranscodeDownloadJob(key, part, final, func(job *transcodeDownloadJob) error {
			return runTranscodeDownload(job, ffmpeg, file, codec, opts)
		})
	}
	fail := func(err error) {
		log.Errorf("transcode download %d %s: %v", file.ID, codec, err)
		if errors.Is(err, transcode.ErrUnavailable) {
			resp.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		resp.WriteHeader(http.StatusInternalServerError)
	}

	if serve() {
		return
	}
	job := start()
	if job == nil {
		// The finished file appeared while this request was starting.
		if !serve() {
			resp.WriteHeader(http.StatusInternalServerError)
		}
		return
	}

	// A HEAD, or a byte range that does not start at the beginning, needs the final size to be
	// answered. The encode carries on and the response waits for it.
	if req.Request.Method == http.MethodHead || rangeNeedsTotal(req.Request.Header.Get("Range")) {
		select {
		case <-job.done:
		case <-req.Request.Context().Done():
			return
		}
		if err := job.result(); err != nil {
			fail(err)
			return
		}
		if !serve() {
			resp.WriteHeader(http.StatusInternalServerError)
		}
		return
	}

	// The first request streams the growing file so the download starts while it encodes.
	select {
	case <-job.startedCh:
	case <-job.done:
		if err := job.result(); err != nil {
			fail(err)
			return
		}
		if !serve() {
			resp.WriteHeader(http.StatusInternalServerError)
		}
		return
	case <-req.Request.Context().Done():
		return
	}

	partial, err := os.Open(part)
	if err != nil {
		// The encode finished and renamed its file before it could be opened.
		if serve() {
			return
		}
		log.Errorf("transcode download %d %s: %v", file.ID, codec, err)
		resp.WriteHeader(http.StatusInternalServerError)
		return
	}
	defer partial.Close()

	h := resp.Header()
	h.Set("Content-Type", "video/mp4")
	h.Set("Content-Disposition", disposition)
	resp.WriteHeader(http.StatusOK)
	if flusher, ok := resp.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
	began := time.Now()
	sent, streamErr := copyGrowingDownload(req.Request.Context(), resp.ResponseWriter, partial, job)
	log.Infof("transcode download %d %s %d Mbps: sent %d bytes in %s (%v)",
		file.ID, codec, bitrate, sent, time.Since(began).Round(time.Millisecond), streamErr)
	if streamFailed(req.Request.Context(), streamErr) {
		panic(http.ErrAbortHandler)
	}
}

// rangeNeedsTotal reports whether a Range header cannot be served from a file whose size is
// still unknown. A range starting at zero is answered like a full request.
func rangeNeedsTotal(header string) bool {
	spec, found := strings.CutPrefix(strings.TrimSpace(header), "bytes=")
	if !found {
		return false
	}
	spec = strings.TrimSpace(strings.SplitN(spec, ",", 2)[0])
	return !strings.HasPrefix(spec, "0-")
}

// serveTranscodeDownload sends a finished download with Content-Length and byte range support.
// It reports false, without writing anything, when the file does not exist.
func serveTranscodeDownload(req *restful.Request, resp *restful.Response, path, filename, disposition string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	// The modification time also records the last use, for cleanup of old downloads. ServeContent
	// is given no modification time, so the changing last-use time is not sent as Last-Modified.
	now := time.Now()
	_ = os.Chtimes(path, now, now)
	h := resp.Header()
	h.Set("Content-Type", "video/mp4")
	h.Set("Content-Disposition", disposition)
	http.ServeContent(resp.ResponseWriter, req.Request, filename, time.Time{}, file)
	return true
}

// runTranscodeDownload chooses the quality encoder and runs it, retrying on the CPU when the
// hardware encoder failed before producing any output.
func runTranscodeDownload(job *transcodeDownloadJob, ffmpeg string, file models.File, codec string, opts transcode.Options) error {
	hw := transcode.RefreshVRAM(transcode.Detect(ffmpeg))
	plan := transcode.PlanForQuality(codec, hw, opts, file.VideoWidth, file.VideoHeight, file.VideoAvgFrameRateVal)
	if plan.Unavailable {
		log.Warnf("transcode download %d %s: %s; refusing", file.ID, codec, strings.Join(plan.Notes, "; "))
		return transcode.ErrUnavailable
	}
	plans := []transcode.Plan{plan}
	if software, ok := plan.SoftwarePlan(hw); ok {
		if hardwareDownloadFailed(job.key) {
			plans = []transcode.Plan{software}
		} else {
			plans = append(plans, software)
		}
	}

	var lastErr error
	for i, p := range plans {
		p = withGPUDecode(p, file, streamPixFmtWait)
		if len(p.Notes) > 0 {
			log.Infof("transcode download %d %s: %s: %s", file.ID, codec, p.Label(), strings.Join(p.Notes, "; "))
		}
		began := time.Now()
		size, err := encodeTranscodeDownload(job, ffmpeg, file, opts, p)
		if err == nil {
			log.Infof("transcode download %d %s %d Mbps: %s wrote %d bytes in %s",
				file.ID, codec, opts.BitrateMbps, p.Label(), size, time.Since(began).Round(time.Millisecond))
			return nil
		}
		lastErr = err
		if i+1 >= len(plans) {
			break
		}
		if job.written.Load() > 0 {
			// Output may already have reached a client; it cannot continue from a new encode.
			markHardwareDownloadFailed(job.key)
			break
		}
		log.Warnf("transcode download %d %s %d Mbps: %s failed, encoding on the CPU instead: %v",
			file.ID, codec, opts.BitrateMbps, p.Label(), err)
	}
	return lastErr
}

// encodeTranscodeDownload runs one quality encode to the job's part file and returns its size.
func encodeTranscodeDownload(job *transcodeDownloadJob, ffmpeg string, file models.File, opts transcode.Options, plan transcode.Plan) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(job.part), 0o755); err != nil {
		return 0, err
	}
	out, err := os.OpenFile(job.part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, err
	}
	defer out.Close()
	job.written.Store(0)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	process, err := startFFmpeg(ctx, transcode.DownloadArgs(ffmpeg, file.GetPath(), opts, plan))
	if err != nil {
		return 0, err
	}
	writer := &downloadWriter{f: out, job: job}

	// The header is written once the encoders have opened, so a request waiting for startedCh
	// only starts streaming after the encoder has accepted the output format.
	header, err := transcode.ReadMP4Header(process.Stdout, file.VideoDuration)
	if err != nil {
		return 0, abortDownloadEncode(cancel, process, err)
	}
	if _, err := writer.Write(header); err != nil {
		return 0, abortDownloadEncode(cancel, process, err)
	}
	job.markStarted()
	if err := transcode.PatchFragmentTimes(process.Stdout, writer, header, 0); err != nil {
		return 0, abortDownloadEncode(cancel, process, err)
	}
	if err := process.Wait(); err != nil {
		return 0, err
	}
	return writer.written, nil
}

// abortDownloadEncode ends an encode that failed while reading its output and reports the
// encoder's own error when it has one.
func abortDownloadEncode(cancel context.CancelFunc, process *transcode.Process, cause error) error {
	cancel()
	if waitErr := process.Wait(); waitErr != nil {
		return waitErr
	}
	return cause
}

// downloadWriter writes an encode's output to the part file and records its size for requests
// reading the file while it grows.
type downloadWriter struct {
	f       *os.File
	job     *transcodeDownloadJob
	written int64
}

func (w *downloadWriter) Write(p []byte) (int, error) {
	n, err := w.f.Write(p)
	if n > 0 {
		w.written += int64(n)
		w.job.written.Store(w.written)
	}
	return n, err
}

// copyGrowingDownload copies a part file from its start until the encode finishes, sending
// bytes to w as they are written. It returns when the client goes away.
func copyGrowingDownload(ctx context.Context, w io.Writer, partial *os.File, job *transcodeDownloadJob) (int64, error) {
	buf := make([]byte, transcodeDownloadBuffer)
	var sent int64
	for {
		n, err := partial.ReadAt(buf, sent)
		if n > 0 {
			written, werr := w.Write(buf[:n])
			sent += int64(written)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			if werr == nil && written != n {
				werr = io.ErrShortWrite
			}
			if werr != nil {
				return sent, werr
			}
			continue
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return sent, err
		}
		select {
		case <-job.done:
			if err := job.result(); err != nil {
				return sent, err
			}
			for {
				n, err := partial.ReadAt(buf, sent)
				if n > 0 {
					written, werr := w.Write(buf[:n])
					sent += int64(written)
					if flusher, ok := w.(http.Flusher); ok {
						flusher.Flush()
					}
					if werr == nil && written != n {
						werr = io.ErrShortWrite
					}
					if werr != nil {
						return sent, werr
					}
					continue
				}
				if err != nil && !errors.Is(err, io.EOF) {
					return sent, err
				}
				return sent, nil
			}
		case <-ctx.Done():
			return sent, ctx.Err()
		case <-time.After(transcodeDownloadPoll):
		}
	}
}

var transcodeDownloadCleanup sync.Once

// startTranscodeDownloadCleanup removes old download files now and once an hour after.
func startTranscodeDownloadCleanup() {
	transcodeDownloadCleanup.Do(func() {
		go func() {
			cleanTranscodeDownloads()
			ticker := time.NewTicker(transcodeDownloadCleanupInterval)
			defer ticker.Stop()
			for range ticker.C {
				cleanTranscodeDownloads()
			}
		}()
	})
}

// cleanTranscodeDownloads deletes download files that have been inactive for more than seven
// days. Files of running encodes are kept.
func cleanTranscodeDownloads() {
	dir := transcodeDownloadDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-transcodeDownloadRetention)
	removed := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		switch {
		case strings.HasSuffix(name, ".mp4"):
		case strings.HasSuffix(name, ".part"):
			if activeTranscodeDownload(strings.TrimSuffix(name, ".part")) {
				continue
			}
		default:
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err == nil {
			removed++
		}
	}
	if removed > 0 {
		log.Infof("transcode download: removed %d files inactive for more than 7 days", removed)
	}
	transcodeDownloads.mu.Lock()
	for key, when := range transcodeDownloads.hwFailed {
		if time.Since(when) >= transcodeDownloadHardwareFailureTTL {
			delete(transcodeDownloads.hwFailed, key)
		}
	}
	transcodeDownloads.mu.Unlock()
}
