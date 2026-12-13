package ytdl

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mxpv/podsync/pkg/feed"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"

	"github.com/mxpv/podsync/pkg/model"
)

const (
	DefaultDownloadTimeout = 10 * time.Minute
	UpdatePeriod           = 24 * time.Hour
)

type PlaylistMetadataThumbnail struct {
	Id         string `json:"id"`
	Url        string `json:"url"`
	Resolution string `json:"resolution"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
}

type PlaylistMetadata struct {
	Id          string                      `json:"id"`
	Title       string                      `json:"title"`
	Description string                      `json:"description"`
	Thumbnails  []PlaylistMetadataThumbnail `json:"thumbnails"`
	Channel     string                      `json:"channel"`
	ChannelId   string                      `json:"channel_id"`
	ChannelUrl  string                      `json:"channel_url"`
	WebpageUrl  string                      `json:"webpage_url"`
}

var (
	ErrTooManyRequests = errors.New(http.StatusText(http.StatusTooManyRequests))
)

// Config is a youtube-dl related configuration
type Config struct {
	// SelfUpdate toggles self update every 24 hour
	SelfUpdate bool `toml:"self_update"`
	// Timeout in minutes for youtube-dl process to finish download
	Timeout int `toml:"timeout"`
	// CustomBinary is a custom path to youtube-dl, this allows using various youtube-dl forks.
	CustomBinary string `toml:"custom_binary"`
	// Verbose streams youtube-dl stdout/stderr to the logger in real time
	// (line-by-line, including progress updates) in addition to capturing it.
	// Useful for debugging slow/stuck downloads. Real-time streaming is also
	// automatically enabled when the global log level is debug.
	Verbose bool `toml:"verbose"`
}

type YoutubeDl struct {
	path       string
	timeout    time.Duration
	verbose    bool
	updateLock sync.Mutex // Don't call youtube-dl while self updating
}

func New(ctx context.Context, cfg Config) (*YoutubeDl, error) {
	var (
		path string
		err  error
	)

	if cfg.CustomBinary != "" {
		path = cfg.CustomBinary

		// Don't update custom youtube-dl binaries.
		log.Warnf("using custom youtube-dl binary, turning self updates off")
		cfg.SelfUpdate = false
	} else {
		path, err = exec.LookPath("youtube-dl")
		if err != nil {
			return nil, errors.Wrap(err, "youtube-dl binary not found")
		}

		log.Debugf("found youtube-dl binary at %q", path)
	}

	timeout := DefaultDownloadTimeout
	if cfg.Timeout > 0 {
		timeout = time.Duration(cfg.Timeout) * time.Minute
	}

	log.Debugf("download timeout: %d min(s)", int(timeout.Minutes()))

	ytdl := &YoutubeDl{
		path:    path,
		timeout: timeout,
		verbose: cfg.Verbose,
	}

	// Make sure youtube-dl exists
	version, err := ytdl.exec(ctx, "--version")
	if err != nil {
		return nil, errors.Wrap(err, "could not find youtube-dl")
	}

	log.Infof("using youtube-dl %s", version)

	if err := ytdl.ensureDependencies(ctx); err != nil {
		return nil, err
	}

	if cfg.SelfUpdate {
		// Do initial blocking update at launch
		if err := ytdl.Update(ctx); err != nil {
			log.WithError(err).Error("failed to update youtube-dl")
		}

		go func() {
			for {
				time.Sleep(UpdatePeriod)

				if err := ytdl.Update(context.Background()); err != nil {
					log.WithError(err).Error("update failed")
				}
			}
		}()
	}

	return ytdl, nil
}

func (dl *YoutubeDl) ensureDependencies(ctx context.Context) error {
	found := false

	if path, err := exec.LookPath("ffmpeg"); err == nil {
		found = true

		output, err := exec.CommandContext(ctx, path, "-version").CombinedOutput()
		if err != nil {
			return errors.Wrap(err, "could not get ffmpeg version")
		}

		log.Infof("found ffmpeg: %s", output)
	}

	if path, err := exec.LookPath("avconv"); err == nil {
		found = true

		output, err := exec.CommandContext(ctx, path, "-version").CombinedOutput()
		if err != nil {
			return errors.Wrap(err, "could not get avconv version")
		}

		log.Infof("found avconv: %s", output)
	}

	if !found {
		return errors.New("either ffmpeg or avconv required to run Podsync")
	}

	return nil
}

func (dl *YoutubeDl) Update(ctx context.Context) error {
	dl.updateLock.Lock()
	defer dl.updateLock.Unlock()

	log.Info("updating youtube-dl")
	output, err := dl.exec(ctx, "--update", "--verbose")
	if err != nil {
		log.WithError(err).Error(output)
		return errors.Wrap(err, "failed to self update youtube-dl")
	}

	log.Info(output)
	return nil
}

func (dl *YoutubeDl) PlaylistMetadata(ctx context.Context, url string) (metadata PlaylistMetadata, err error) {
	log.Info("getting playlist metadata for: ", url)
	args := []string{
		"--playlist-items", "0",
		"-J",            // JSON output
		"-q",            // quiet mode
		"--no-warnings", // suppress warnings
		url,
	}
	dl.updateLock.Lock()
	defer dl.updateLock.Unlock()
	output, err := dl.exec(ctx, args...)
	if err != nil {
		log.WithError(err).Errorf("youtube-dl error: %s", url)

		// YouTube might block host with HTTP Error 429: Too Many Requests
		if strings.Contains(output, "HTTP Error 429") {
			return PlaylistMetadata{}, ErrTooManyRequests
		}

		log.Error(output)
		return PlaylistMetadata{}, errors.New(output)
	}

	var playlistMetadata PlaylistMetadata
	json.Unmarshal([]byte(output), &playlistMetadata)
	return playlistMetadata, nil
}

func (dl *YoutubeDl) Download(ctx context.Context, feedConfig *feed.Config, episode *model.Episode) (r io.ReadCloser, err error) {
	tmpDir, err := os.MkdirTemp("", "podsync-")
	if err != nil {
		return nil, errors.Wrap(err, "failed to get temp dir for download")
	}

	defer func() {
		if err != nil {
			err1 := os.RemoveAll(tmpDir)
			if err1 != nil {
				log.Errorf("could not remove temp dir: %v", err1)
			}
		}
	}()

	baseName := feed.EpisodeBaseName(feedConfig, episode)
	// filePath with YoutubeDl template format
	filePath := filepath.Join(tmpDir, fmt.Sprintf("%s.%s", baseName, "%(ext)s"))

	args := buildArgs(feedConfig, episode, filePath, dl.streamOutput())

	dl.updateLock.Lock()
	defer dl.updateLock.Unlock()

	// When verbose, poll the temp directory for file-size progress. This
	// compensates for yt-dlp swallowing ffmpeg's stderr during post-
	// processing (see yt-dlp#1720, #15138): the watcher emits log lines
	// showing every growing file so you can see the download and any
	// ffmpeg extract/remux/merge steps making progress.
	var watcherDone chan struct{}
	if dl.streamOutput() {
		watcherDone = make(chan struct{})
		go watchTempDir(tmpDir, watcherDone)
	}

	output, err := dl.exec(ctx, args...)

	if watcherDone != nil {
		close(watcherDone)
	}
	if err != nil {
		log.WithError(err).Errorf("youtube-dl error: %s", filePath)

		// YouTube might block host with HTTP Error 429: Too Many Requests
		if strings.Contains(output, "HTTP Error 429") {
			return nil, ErrTooManyRequests
		}

		log.Error(output)

		return nil, errors.New(output)
	}

	// filePath now with the final extension
	filePath = filepath.Join(tmpDir, feed.EpisodeName(feedConfig, episode))
	f, err := os.Open(filePath)
	if err != nil {
		return nil, errors.Wrap(err, "failed to open downloaded file")
	}

	return &tempFile{File: f, dir: tmpDir}, nil
}

func (dl *YoutubeDl) exec(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, dl.timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, dl.path, args...)

	// When verbose mode is enabled (either via config or debug log level),
	// stream youtube-dl output line-by-line to the logger in real time while
	// also capturing it for error reporting. Otherwise, fall back to the
	// simpler CombinedOutput behavior.
	if !dl.streamOutput() {
		output, err := cmd.CombinedOutput()
		if err != nil {
			return string(output), errors.Wrap(err, "failed to execute youtube-dl")
		}
		return string(output), nil
	}

	var buf bytes.Buffer
	var bufMu sync.Mutex

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", errors.Wrap(err, "failed to create stdout pipe")
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return "", errors.Wrap(err, "failed to create stderr pipe")
	}

	if err := cmd.Start(); err != nil {
		return "", errors.Wrap(err, "failed to start youtube-dl")
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go streamPipe(stdout, &buf, &bufMu, &wg)
	go streamPipe(stderr, &buf, &bufMu, &wg)
	wg.Wait()

	err = cmd.Wait()
	output := buf.String()
	if err != nil {
		return output, errors.Wrap(err, "failed to execute youtube-dl")
	}
	return output, nil
}

// streamOutput reports whether youtube-dl output should be streamed to the
// logger in real time.
func (dl *YoutubeDl) streamOutput() bool {
	return dl.verbose || log.GetLevel() >= log.DebugLevel
}

// streamPipe reads from r and emits each line (split on both \n and \r so
// youtube-dl progress updates are visible) to the logger, while also writing
// raw bytes into buf for error reporting.
func streamPipe(r io.Reader, buf *bytes.Buffer, mu *sync.Mutex, wg *sync.WaitGroup) {
	defer wg.Done()

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	scanner.Split(scanLinesCR)

	for scanner.Scan() {
		line := scanner.Bytes()

		mu.Lock()
		buf.Write(line)
		buf.WriteByte('\n')
		mu.Unlock()

		trimmed := strings.TrimRight(string(line), "\r\n")
		if trimmed == "" {
			continue
		}
		log.Infof("[youtube-dl] %s", trimmed)
	}

	if err := scanner.Err(); err != nil {
		// A line longer than the scanner buffer stops the scanner. Keep
		// reading, or youtube-dl blocks once the pipe is full and hangs
		// until the download timeout.
		log.WithError(err).Warn("failed to read youtube-dl output line by line")
		rest, _ := io.ReadAll(r)
		mu.Lock()
		buf.Write(rest)
		mu.Unlock()
	}
}

// scanLinesCR is a bufio.SplitFunc that splits on both \n and \r so that
// youtube-dl progress updates (which are separated by carriage returns) are
// emitted as individual tokens.
func scanLinesCR(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	if i := bytes.IndexAny(data, "\r\n"); i >= 0 {
		return i + 1, data[0:i], nil
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// watchTempDir periodically logs the size of every regular file in dir so
// that ffmpeg post-processing progress is visible, since yt-dlp does not
// forward ffmpeg's stderr on success. During multi-stream downloads (e.g.
// video + audio being fetched in parallel for a merge), all growing files
// are reported. It returns when done is closed.
func watchTempDir(dir string, done <-chan struct{}) {
	const interval = 3 * time.Second

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Per-file size state so we only log files whose size actually changed
	// since the previous tick, and we can report files that disappeared.
	prev := map[string]int64{}

	for {
		select {
		case <-done:
			return
		case <-ticker.C:
		}

		cur := listRegularFiles(dir)

		// Report new / grown files in stable (alphabetical) order.
		names := make([]string, 0, len(cur))
		for name := range cur {
			names = append(names, name)
		}
		sort.Strings(names)

		for _, name := range names {
			size := cur[name]
			if oldSize, ok := prev[name]; ok && oldSize == size {
				// Unchanged since last tick; skip to avoid spam.
				continue
			}
			log.Infof("[ffmpeg] %s: %s", name, humanBytes(size))
		}

		// Report files that were present last tick but are now gone (yt-dlp
		// deletes intermediates after post-processing).
		for name := range prev {
			if _, stillThere := cur[name]; !stillThere {
				log.Infof("[ffmpeg] %s: removed", name)
			}
		}

		prev = cur
	}
}

// listRegularFiles returns a map of regular-file names (without dir) to their
// sizes. Non-regular entries (directories, symlinks, etc.) are skipped. On
// error, returns nil.
func listRegularFiles(dir string) map[string]int64 {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	out := make(map[string]int64, len(entries))
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out[e.Name()] = info.Size()
	}
	return out
}

// humanBytes formats a byte count as a short human-readable string (KiB/MiB/GiB).
func humanBytes(n int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case n >= gib:
		return fmt.Sprintf("%.2f GiB", float64(n)/float64(gib))
	case n >= mib:
		return fmt.Sprintf("%.2f MiB", float64(n)/float64(mib))
	case n >= kib:
		return fmt.Sprintf("%.2f KiB", float64(n)/float64(kib))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func buildArgs(feedConfig *feed.Config, episode *model.Episode, outputFilePath string, verbose bool) []string {
	var args []string

	switch feedConfig.Format {
	case model.FormatVideo:
		// Video, mp4, high by default

		format := "bestvideo[ext=mp4][vcodec^=avc1]+bestaudio[ext=m4a]/best[ext=mp4][vcodec^=avc1]/best[ext=mp4]/best"

		if feedConfig.Quality == model.QualityLow {
			format = "worstvideo[ext=mp4][vcodec^=avc1]+worstaudio[ext=m4a]/worst[ext=mp4][vcodec^=avc1]/worst[ext=mp4]/worst"
		} else if feedConfig.Quality == model.QualityHigh && feedConfig.MaxHeight > 0 {
			format = fmt.Sprintf("bestvideo[height<=%d][ext=mp4][vcodec^=avc1]+bestaudio[ext=m4a]/best[height<=%d][ext=mp4][vcodec^=avc1]/best[ext=mp4]/best", feedConfig.MaxHeight, feedConfig.MaxHeight)
		}

		args = append(args, "--format", format)

	case model.FormatAudio:
		// Audio, mp3, high by default
		format := "bestaudio"
		if feedConfig.Quality == model.QualityLow {
			format = "worstaudio"
		}

		args = append(args, "--extract-audio", "--audio-format", "mp3", "--format", format)

	default:
		args = append(args, "--audio-format", feedConfig.CustomFormat.Extension, "--format", feedConfig.CustomFormat.YouTubeDLFormat)
	}

	// In verbose mode, force youtube-dl to use newline-separated download
	// progress so each progress tick is an individual log line. Note: we
	// deliberately do NOT pass ffmpeg `-progress pipe:2` via
	// `--postprocessor-args` here because yt-dlp captures ffmpeg's stderr
	// entirely and only logs it on failure (yt-dlp#1720, #15138). Instead,
	// real-time ffmpeg progress is shown via the temp-dir file-size
	// watcher in Download().
	if verbose {
		args = append(args, "--newline")
	}

	// Insert additional per-feed youtube-dl arguments
	args = append(args, feedConfig.YouTubeDLArgs...)

	args = append(args, "--output", outputFilePath, episode.VideoURL)
	return args
}
