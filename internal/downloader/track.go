package downloader

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/vbauerster/mpb/v8"

	"github.com/Aeneaj/qobuz-dl-go/internal/ui"
)

// downloadTrackByID downloads one track on its own, into its album's folder.
func (d *Downloader) downloadTrackByID(ctx context.Context, trackID, baseDir string) error {
	t, err := d.prepareTrack(ctx, trackID, baseDir, 1)
	if err != nil || t == nil {
		return err
	}
	p := d.newProgress(ctx)
	restore := d.withBars(p)
	err = d.fetchTrack(ctx, t, p)
	if p != nil {
		p.Wait()
	}
	restore()
	return err
}

// looseTrack is a track fetched on its own — a track URL, a playlist entry or
// a CSV row — with everything ready but its bytes.
type looseTrack struct {
	trackID  string
	meta     map[string]interface{}
	album    map[string]interface{} // the album meta carries, nil if none
	trackURL map[string]interface{}
	dir      string
	trackFmt string
	title    string
	idx      int // names its temporary file: unique within a batch
}

// prepareTrack does everything for a loose track short of downloading it: the
// link and the metadata, the folder, the skip check, the cover and the header.
// It returns nil, nil for a track already downloaded.
//
// idx names the temporary file, and must differ between tracks downloading at
// once: loose tracks of one album share a folder.
func (d *Downloader) prepareTrack(ctx context.Context, trackID, baseDir string, idx int) (*looseTrack, error) {
	// The skip check is deferred until trackDir + trackFmt are known so it
	// can look at the exact output path; see the alreadyHave call below.
	trackURL, err := d.fileURL(ctx, trackID)
	if err != nil {
		return nil, fmt.Errorf("get track URL: %w", err)
	}

	meta, err := d.Client.GetTrackMeta(ctx, trackID)
	if err != nil {
		return nil, err
	}

	album, _ := meta["album"].(map[string]interface{})

	title := getTitle(meta)
	performer := nestedStr(meta, "performer", "name")
	if performer == "" {
		performer = nestedStr(album, "artist", "name")
	}

	bitDepth, _ := trackURL["bit_depth"].(float64)
	samplingRate, _ := trackURL["sampling_rate"].(float64)
	isMP3 := deliveredIsMP3(trackURL, d.Opts.Quality)
	fileFormat := "FLAC"
	if isMP3 {
		fileFormat = "MP3"
	}

	albumTitle := nestedStr(album, "title")
	albumArtist := nestedStr(album, "artist", "name")
	year := ""
	if rd := nestedStr(album, "release_date_original"); len(rd) >= 4 {
		year = rd[:4]
	}

	folderFmt := cleanFormatStr(d.termOut(), d.Opts.FolderFormat, fileFormat)
	folderName := expandPlaceholders(folderFmt, map[string]string{
		"{artist}":        albumArtist,
		"{album}":         albumTitle,
		"{year}":          year,
		"{bit_depth}":     fmt.Sprintf("%v", int(bitDepth)),
		"{sampling_rate}": fmt.Sprintf("%v", samplingRate),
		"{format}":        fileFormat,
	})
	trackDir, err := safeJoin(baseDir, filepath.FromSlash(folderName))
	if err != nil {
		return nil, fmt.Errorf("resolve track directory: %w", err)
	}
	if err := os.MkdirAll(trackDir, 0755); err != nil {
		return nil, fmt.Errorf("create track directory %q: %w", trackDir, err)
	}

	trackFmt := cleanFormatStr(d.termOut(), d.Opts.TrackFormat, fileFormat)

	// Skip only if recorded in the DB AND the file is still on disk. Done
	// here (after trackDir + trackFmt are known) so the on-disk probe hits
	// the exact path downloadAndTag will write.
	if finalPath, err := finalTrackPath(trackDir, meta, album, trackFmt, isMP3); err == nil {
		if d.alreadyHave(trackID, finalPath) {
			fmt.Fprintf(d.termOut(), "\033[90mTrack %s already downloaded, skipping\033[0m\n", trackID)
			return nil, nil
		}
	}

	// Before the download, not alongside it: the tagger reads it to embed.
	d.downloadCover(ctx, nestedStr(album, "image", "large"), trackDir)

	if d.tui != nil {
		d.tui.Send(ui.MsgAlbum{Title: title, Artist: performer, Format: fileFormat, Tracks: 1})
	} else {
		fmt.Fprintf(d.termOut(), "\n\033[1m♫  %s\033[0m  ·  \033[33m%s — %s\033[0m\n\n", title, performer, fileFormat)
	}

	return &looseTrack{trackID, meta, album, trackURL, trackDir, trackFmt, title, idx}, nil
}

// fetchTrack downloads a prepared track with its bar on p, which is nil
// under the TUI.
func (d *Downloader) fetchTrack(ctx context.Context, t *looseTrack, p *mpb.Progress) error {
	bar := d.newBar(p, t.idx, int(nestedFloat(t.meta, "track_number")), t.title, t.trackID)
	if err := d.downloadAndTag(ctx, t.dir, t.idx, t.trackURL, t.meta, t.album, true, t.trackFmt, bar); err != nil {
		d.failTrack(bar, t.trackID, err)
		return err
	}
	d.recordDownloaded(t.trackID)
	fmt.Fprintf(d.termOut(), "\033[32m✓  Completed: %s\033[0m\n\n", t.title)
	return nil
}

// failTrack closes a failed track's bar. The TUI row shows the cause: termOut
// discards there, so the row is the only place it can appear.
func (d *Downloader) failTrack(bar ProgressBar, trackID string, err error) {
	if d.tui != nil {
		d.tui.Send(ui.MsgFailed{ID: trackID, Err: err})
		return
	}
	bar.Abort(false)
}

// recordDownloaded adds a finished track to the downloads DB, when there is
// one. The file is already on disk, so a failure here is only a warning.
func (d *Downloader) recordDownloaded(trackID string) {
	if d.db == nil {
		return
	}
	if err := d.db.add(trackID); err != nil {
		fmt.Fprintf(d.termOut(), "\033[33mWarning: could not record track in DB: %v\033[0m\n", err)
	}
}

// finalTrackPath computes the on-disk path a track will be written to. It is
// the single source of truth for track output naming: downloadAndTag calls it
// when writing, and callers call it before the skip check so alreadyHave looks
// at the same path. Uses safeJoin + filepath.FromSlash so subfolder templates
// (e.g. "{albumartist}/{album}/{tracktitle}") work portably and cannot escape
// dir via path traversal.
func finalTrackPath(dir string, trackMeta, albumMeta map[string]interface{}, trackFmt string, isMP3 bool) (string, error) {
	ext := ".flac"
	if isMP3 {
		ext = ".mp3"
	}

	trackTitle := getTitle(trackMeta)
	performer := nestedStr(trackMeta, "performer", "name")
	if performer == "" {
		performer = nestedStr(albumMeta, "artist", "name")
	}

	filenameAttrs := map[string]string{
		"{tracknumber}":   fmt.Sprintf("%02d", int(nestedFloat(trackMeta, "track_number"))),
		"{tracktitle}":    trackTitle,
		"{artist}":        performer,
		"{albumartist}":   nestedStr(albumMeta, "artist", "name"),
		"{bit_depth}":     fmt.Sprintf("%v", trackMeta["maximum_bit_depth"]),
		"{sampling_rate}": fmt.Sprintf("%v", trackMeta["maximum_sampling_rate"]),
		"{version}":       fmt.Sprintf("%v", trackMeta["version"]),
	}
	formatted := expandPlaceholders(trackFmt, filenameAttrs)

	// The length limit is per path component, so it applies to the file name
	// alone — any subfolder segments the template produced are left as they
	// are. Trimming the joined path instead (as this did until 2026-09-20)
	// mangled every file name once dir grew past the cap.
	prefix, name := "", formatted
	if i := strings.LastIndex(formatted, "/"); i >= 0 {
		prefix, name = formatted[:i+1], formatted[i+1:]
	}
	name = limitNameBytes(name, ext, idStr(trackMeta["id"]))

	finalFile, err := safeJoin(dir, filepath.FromSlash(prefix+name))
	if err != nil {
		return "", fmt.Errorf("resolve track path: %w", err)
	}
	return finalFile, nil
}

// alreadyHave reports whether a track may be skipped: it must be recorded in
// the downloads DB AND its file must still be present on disk. When the DB
// has the entry but the file is gone (e.g. the user deleted the album), we
// print a note so it is clear why a "previously downloaded" track is being
// re-fetched, then return false so the caller re-downloads it.
func (d *Downloader) alreadyHave(trackID, finalFile string) bool {
	if d.db == nil || !d.db.has(trackID) {
		return false
	}
	if _, err := os.Stat(finalFile); err == nil {
		return true
	}
	fmt.Fprintf(d.termOut(), "\033[90mTrack %s in DB but file is missing — re-downloading\033[0m\n", trackID)
	return false
}

func (d *Downloader) downloadAndTag(
	ctx context.Context,
	dir string,
	idx int,
	trackURLDict map[string]interface{},
	trackMeta map[string]interface{},
	albumMeta map[string]interface{},
	isTrack bool,
	trackFmt string,
	bar ProgressBar,
) error {
	tmpFile := filepath.Join(dir, fmt.Sprintf(".%02d.tmp", idx))
	// Each fallback asks strictly below the last quality asked for, and a
	// link is renewed at most once per track, so the loop ends whatever the
	// responses claim.
	ceiling := d.Opts.Quality
	if fid, _ := trackURLDict["format_id"].(float64); fid != 0 {
		ceiling = min(ceiling, int(fid))
	}
	renewed := false
	for {
		isMP3, finalFile, err := d.trackTarget(dir, trackURLDict, trackMeta, albumMeta, trackFmt)
		if err != nil {
			return err
		}
		if _, err := os.Stat(finalFile); err == nil {
			if bar != nil {
				bar.Abort(true) // hide already-downloaded bars
			}
			return nil
		}

		fileURL, _ := trackURLDict["url"].(string)
		err = d.downloadWithProgress(ctx, fileURL, tmpFile, bar)
		if err == nil {
			err = d.tagAndRename(tmpFile, dir, finalFile, trackMeta, albumMeta, isTrack, isMP3)
			if err != nil {
				os.Remove(tmpFile)
				return fmt.Errorf("save track: %w", err)
			}
			return nil
		}
		os.Remove(tmpFile)
		err = fmt.Errorf("download: %w", err)
		if ctx.Err() != nil {
			return err
		}

		// An expired link says nothing about the quality: renew it at the
		// same one. Going straight to the fallback saved a 24-bit track as
		// 16-bit — or failed it with --no-fallback — on any album that took
		// longer to download than the links last.
		if errors.Is(err, errLinkExpired) && !renewed {
			renewed = true
			if fresh, ferr := d.fileURLAt(ctx, idStr(trackMeta["id"]), ceiling); ferr == nil {
				if bar != nil {
					bar.SetCurrent(0)
				}
				trackURLDict = fresh
				continue
			}
		}

		// getFileUrl can answer fine for a file the CDN cannot serve: album
		// 0060254736219, track 11 at 24 bit, sends 1 byte of 54 MB and hangs
		// up every time, while its 16-bit file downloads. So a quality whose
		// bytes never arrive is treated like one getFileUrl turns down.
		if !d.Opts.QualityFallback {
			return err
		}
		lower, q, ferr := d.fileURLBelow(ctx, idStr(trackMeta["id"]), ceiling)
		if ferr != nil {
			return fmt.Errorf("%w, and no lower quality is available", err)
		}
		ceiling = q
		if bar != nil {
			bar.SetCurrent(0)
		}
		trackURLDict = lower
	}
}

// trackTarget reports where a track goes and whether it is MP3. It reads the
// format off the response, not Options.Quality: a fallback to 5 delivers MP3
// bytes for a lossless request, and the extension and the tagger have to
// follow the bytes.
func (d *Downloader) trackTarget(dir string, trackURLDict, trackMeta, albumMeta map[string]interface{}, trackFmt string) (bool, string, error) {
	isMP3 := deliveredIsMP3(trackURLDict, d.Opts.Quality)
	finalFile, err := finalTrackPath(dir, trackMeta, albumMeta, trackFmt, isMP3)
	if err != nil {
		return false, "", err
	}

	// Support subfolder templates in track_format (e.g. "{albumartist}/{album}/...").
	// safeJoin (inside finalTrackPath) already guaranteed the parent is inside dir.
	if parent := filepath.Dir(finalFile); parent != dir {
		if err := os.MkdirAll(parent, 0755); err != nil {
			return false, "", fmt.Errorf("create track parent directory %q: %w", parent, err)
		}
	}

	return isMP3, finalFile, nil
}

// tagAndRename tags the downloaded tmpFile and moves it to finalFile. A
// tagging failure is reported, and the untagged audio still kept. The error
// says the track did not reach finalFile, so it must not count as downloaded.
func (d *Downloader) tagAndRename(tmpFile, dir, finalFile string, trackMeta, albumMeta map[string]interface{}, isTrack, isMP3 bool) error {
	var err error
	if isMP3 {
		err = tagMP3(tmpFile, dir, finalFile, trackMeta, albumMeta, isTrack, d.Opts.EmbedArt)
	} else {
		err = tagFLAC(d.termOut(), tmpFile, dir, finalFile, trackMeta, albumMeta, isTrack, d.Opts.EmbedArt)
	}
	if err != nil {
		fmt.Fprintf(d.termOut(), "\033[31mWarning: could not tag %s: %v\033[0m\n", filepath.Base(finalFile), err)
		// Still rename even if tagging failed
		return os.Rename(tmpFile, finalFile)
	}
	return nil
}

// fileURL asks for the track at the requested quality and, when that cannot
// be served in full, at each lower one — never higher, which would overrule
// the cap the user set. Qobuz seldom says "not at this quality" with an HTTP
// error: it answers 200 with a 30-second preview, a zero sampling rate or no
// URL. Those used to skip the track silently without trying the quality below,
// so a track that failed at 7 downloaded fine at 6 (issue #12).
func (d *Downloader) fileURL(ctx context.Context, trackID string) (map[string]interface{}, error) {
	info, err := d.fileURLAt(ctx, trackID, d.Opts.Quality)
	if err == nil {
		return info, nil
	}
	err = fmt.Errorf("at %s: %w", Qualities[d.Opts.Quality], err)
	if !d.Opts.QualityFallback {
		return nil, err
	}
	info, _, ferr := d.fileURLBelow(ctx, trackID, d.Opts.Quality)
	if ferr != nil {
		return nil, fmt.Errorf("%w, and no lower quality is available", err)
	}
	return info, nil
}

// fileURLBelow returns the track at the best quality under ceiling that
// Qobuz serves in full, and the quality it asked for; it says so on the
// terminal.
func (d *Downloader) fileURLBelow(ctx context.Context, trackID string, ceiling int) (map[string]interface{}, int, error) {
	for _, q := range []int{27, 7, 6, 5} {
		if q >= ceiling {
			continue
		}
		if info, qerr := d.fileURLAt(ctx, trackID, q); qerr == nil {
			fmt.Fprintf(d.termOut(), "\033[33mQuality fallback to %s for track %s\033[0m\n", Qualities[q], trackID)
			return info, q, nil
		}
	}
	return nil, 0, errors.New("no lower quality is available")
}

// errDowngraded is a track Qobuz only serves below the quality asked for, when
// the user turned the quality fallback off.
var errDowngraded = errors.New("only a lower quality is offered")

// fileURLAt asks for the track at exactly quality q and returns the answer
// only if it holds a full track to download. Qobuz may answer with a lower
// quality than q; without the quality fallback that is errDowngraded.
func (d *Downloader) fileURLAt(ctx context.Context, trackID string, q int) (map[string]interface{}, error) {
	info, err := d.Client.GetTrackURL(ctx, trackID, q, "")
	if err == nil {
		err = unservable(info)
	}
	if err == nil && !d.Opts.QualityFallback && downgraded(info) {
		err = errDowngraded
	}
	if err != nil {
		return nil, err
	}
	return info, nil
}

// downgraded reports whether Qobuz says it answered a track/getFileUrl request
// with a lower quality than the one asked for.
func downgraded(info map[string]interface{}) bool {
	restrictions, _ := info["restrictions"].([]interface{})
	for _, r := range restrictions {
		if rm, _ := r.(map[string]interface{}); nestedStr(rm, "code") == qlDowngrade {
			return true
		}
	}
	return false
}

// unservable says why a successful track/getFileUrl response still has no
// full track to download, or returns nil.
func unservable(info map[string]interface{}) error {
	if _, isSample := info["sample"]; isSample {
		return errors.New("only a 30-second preview is offered")
	}
	if sr, _ := info["sampling_rate"].(float64); sr == 0 {
		return errors.New("no playable format is offered")
	}
	if u, _ := info["url"].(string); u == "" {
		return errors.New("no download URL is offered")
	}
	return nil
}
