package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/tangeai/tirtc-client-go/v2/storage"
)

const (
	maximumMediaFileSize = int64(512 << 20)
	operationTimeout     = 10 * time.Minute
	operationSettleTime  = 5 * time.Second
	resourceCloseTimeout = 30 * time.Second
)

type cloudStorageConfig struct {
	endpoint, cacheDir, outputDir string
	startTime, endTime            time.Time
	audioChannelID                *uint8
	videoChannelIDs               []uint8
	rawDumpSeconds                uint
	rawDump                       bool
	rawDumpCopyTo                 string
	uploadLogs                    bool
	caseID                        string
}

type optionalUintFlag struct {
	value uint
	set   bool
}

func (value *optionalUintFlag) String() string {
	if !value.set {
		return ""
	}
	return strconv.FormatUint(uint64(value.value), 10)
}

func (value *optionalUintFlag) Set(text string) error {
	parsed, err := strconv.ParseUint(text, 10, 8)
	if err != nil {
		return err
	}
	value.value, value.set = uint(parsed), true
	return nil
}

type uintListFlag []uint

func (value *uintListFlag) String() string {
	parts := make([]string, len(*value))
	for index, item := range *value {
		parts[index] = strconv.FormatUint(uint64(item), 10)
	}
	return strings.Join(parts, ",")
}

func (value *uintListFlag) Set(text string) error {
	parsed, err := strconv.ParseUint(text, 10, 8)
	if err != nil {
		return err
	}
	*value = append(*value, uint(parsed))
	return nil
}

type videoOutputPair struct {
	channelID uint8
	decoded   *storage.VideoOutput
	encoded   *storage.EncodedVideoOutput
	frames    *frameSignals
}

type frameSignals struct {
	audio, video, encodedAudio, encodedVideo, encodedVideoKeyFrame *frameSignal
}

type frameSignal struct {
	count atomic.Uint64
	ready chan struct{}
}

type frameSnapshot struct {
	audio, video, encodedAudio, encodedVideo, encodedVideoKeyFrame uint64
}

func newFrameSignals() *frameSignals {
	return &frameSignals{
		audio: newFrameSignal(), video: newFrameSignal(),
		encodedAudio: newFrameSignal(), encodedVideo: newFrameSignal(),
		encodedVideoKeyFrame: newFrameSignal(),
	}
}

func newFrameSignal() *frameSignal {
	return &frameSignal{ready: make(chan struct{}, 8)}
}

func (s *frameSignal) notify() {
	s.count.Add(1)
	select {
	case s.ready <- struct{}{}:
	default:
	}
}

func (s *frameSignals) snapshot() frameSnapshot {
	return frameSnapshot{
		audio: s.audio.count.Load(), video: s.video.count.Load(),
		encodedAudio: s.encodedAudio.count.Load(), encodedVideo: s.encodedVideo.count.Load(),
		encodedVideoKeyFrame: s.encodedVideoKeyFrame.count.Load(),
	}
}

// Network failures keep the original public code and exact operation. Cleanup
// signs the observation only after all application-owned resources are released.
type networkOperationFailure struct {
	callsite string
	code     int32
	cause    error
}

func (failure *networkOperationFailure) Error() string { return failure.cause.Error() }
func (failure *networkOperationFailure) Unwrap() error { return failure.cause }
func networkFailure(callsite string, err error) error {
	var public *storage.Error
	if errors.As(err, &public) {
		switch public.Code {
		case 6009, 6011, 6013, 6018, 6021, 6047, 6084, 6086, 6136, 6137, 6149:
			return &networkOperationFailure{callsite: callsite, code: public.Code, cause: err}
		}
	}
	return err
}

func finishNetworkFailure(outputDir string, original, cleanupErr error) error {
	resultErr := errors.Join(original, cleanupErr)
	var failure *networkOperationFailure
	if cleanupErr == nil && errors.As(original, &failure) {
		payload, err := json.Marshal(map[string]any{
			"schema": "tirtc.headless-network-failure/v1", "callsite": failure.callsite,
			"public_error":     map[string]any{"code": failure.code, "source": "go-public-sdk"},
			"cleanup_complete": true,
		})
		if err == nil {
			err = os.WriteFile(filepath.Join(outputDir, "network-failure.json"), append(payload, '\n'), 0o600)
		}
		resultErr = errors.Join(resultErr, err)
	}
	return resultErr
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() (resultErr error) {
	config, err := parseConfig()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(config.outputDir, 0o700); err != nil {
		return fmt.Errorf("prepare output directory: %w", err)
	}
	if err := os.Remove(filepath.Join(config.outputDir, "network-failure.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear prior network failure evidence: %w", err)
	}
	appID := os.Getenv("TI_CLOUD_STORAGE_APP_ID")
	accessKeyID := os.Getenv("TI_CLOUD_STORAGE_ACCESS_KEY_ID")
	accessKeySecret := os.Getenv("TI_CLOUD_STORAGE_ACCESS_KEY_SECRET")
	deviceID := os.Getenv("TI_CLOUD_STORAGE_DEVICE_ID")
	if appID == "" || accessKeyID == "" || accessKeySecret == "" || deviceID == "" {
		return errors.New("TI_CLOUD_STORAGE_APP_ID, TI_CLOUD_STORAGE_ACCESS_KEY_ID, TI_CLOUD_STORAGE_ACCESS_KEY_SECRET, and TI_CLOUD_STORAGE_DEVICE_ID are required")
	}
	client, err := storage.NewClient(storage.ClientOptions{
		AppID: appID, AccessKeyID: accessKeyID, AccessKeySecret: accessKeySecret,
		CacheDir: config.cacheDir, Endpoint: config.endpoint,
	})
	if err != nil {
		return fmt.Errorf("initialize Ti Cloud Storage: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var replay *storage.Replay
	var audio *storage.AudioOutput
	var encodedAudio *storage.EncodedAudioOutput
	var videos []videoOutputPair
	cleaned := false
	closeReplayResources := func(closeCtx context.Context) error {
		var closeErrors []error
		for index := len(videos) - 1; index >= 0; index-- {
			pair := &videos[index]
			if pair.encoded != nil {
				err := closeEventually(closeCtx, pair.encoded.Close)
				closeErrors = append(closeErrors, err)
				if err == nil {
					pair.encoded = nil
				}
			}
			if pair.decoded != nil {
				err := closeEventually(closeCtx, pair.decoded.Close)
				closeErrors = append(closeErrors, err)
				if err == nil {
					pair.decoded = nil
				}
			}
		}
		if encodedAudio != nil {
			err := closeEventually(closeCtx, encodedAudio.Close)
			closeErrors = append(closeErrors, err)
			if err == nil {
				encodedAudio = nil
			}
		}
		if audio != nil {
			err := closeEventually(closeCtx, audio.Close)
			closeErrors = append(closeErrors, err)
			if err == nil {
				audio = nil
			}
		}
		if replay != nil {
			err := closeEventually(closeCtx, replay.Close)
			closeErrors = append(closeErrors, err)
			if err == nil {
				replay = nil
			}
		}
		return errors.Join(closeErrors...)
	}
	cleanup := func() error {
		if cleaned {
			return nil
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), resourceCloseTimeout)
		defer cleanupCancel()
		cleanupErrors := []error{closeReplayResources(cleanupCtx)}
		cleanupErrors = append(cleanupErrors, closeEventually(cleanupCtx, client.Close))
		err := errors.Join(cleanupErrors...)
		cleaned = err == nil
		return err
	}
	defer func() {
		resultErr = finishNetworkFailure(config.outputDir, resultErr, cleanup())
	}()

	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return err
	}
	startDate := config.startTime.In(location).Format(time.DateOnly)
	endDate := config.endTime.In(location).Format(time.DateOnly)
	queryCtx, cancelQuery := context.WithTimeout(ctx, operationTimeout)
	_, err = client.ListRecordingDays(queryCtx, deviceID, startDate, endDate)
	cancelQuery()
	if err != nil {
		return networkFailure("cloud.initial_query", fmt.Errorf("list recording days: %w", err))
	}
	queryCtx, cancelQuery = context.WithTimeout(ctx, operationTimeout)
	ranges, err := client.ListRecordings(queryCtx, deviceID, config.startTime, config.endTime)
	cancelQuery()
	if err != nil {
		return networkFailure("cloud.initial_query", fmt.Errorf("list recording ranges: %w", err))
	}
	ordered := newestFirstRecordingRanges(ranges)
	if len(ordered) == 0 {
		return errors.New("no recording is available in the requested window")
	}
	selected := ordered[0]
	if config.audioChannelID == nil && len(config.videoChannelIDs) == 0 {
		fmt.Println("recording query completed; no media selected")
		return cleanup()
	}

	terminal := make(chan error, 1)
	failures := make(chan error, 16)
	audioFrames := newFrameSignals()
	replay, err = client.NewReplay(deviceID, storage.ReplayOptions{
		OnCompleted: func() { notifyTerminal(terminal, nil) },
		OnError: func(err error) {
			notifyError(failures, err)
			notifyTerminal(terminal, err)
		},
		OnRecordingGap: func(gap storage.RecordingGap) {
			fmt.Printf("replay gap %s..%s tracks=%v reasons=%v\n", gap.Range.StartTime, gap.Range.EndTime, gap.Tracks, gap.Reasons)
		},
	})
	if err != nil {
		return networkFailure("cloud.open_start", fmt.Errorf("create replay: %w", err))
	}
	if config.audioChannelID != nil {
		audio, encodedAudio, err = createAudioOutputs(audioFrames, failures)
		if err != nil {
			return err
		}
		if err := encodedAudio.Attach(replay, *config.audioChannelID); err != nil {
			return fmt.Errorf("attach encoded audio: %w", err)
		}
	}
	for _, channelID := range config.videoChannelIDs {
		pair, createErr := createVideoOutputs(channelID, failures)
		if createErr != nil {
			return createErr
		}
		videos = append(videos, pair)
		if err := pair.encoded.Attach(replay, channelID); err != nil {
			return fmt.Errorf("attach encoded video %d: %w", channelID, err)
		}
	}
	for _, pair := range videos {
		image, err := pair.decoded.TakeSnapshot()
		if !errors.Is(err, storage.ErrNoFrame) {
			if err == nil {
				_ = image.Delete()
			}
			return fmt.Errorf("zero-frame snapshot: %w", errors.Join(err, errors.New("ErrNoFrame required")))
		}
	}
	if err := replay.Play(selected.StartTime, selected.EndTime); err != nil {
		return networkFailure("cloud.open_start", fmt.Errorf("play replay: %w", err))
	}
	var rawDump *storage.RawDump
	var rawDumpStarted time.Time
	if config.rawDump {
		audioIDs := make([]uint8, 0, 1)
		if config.audioChannelID != nil {
			audioIDs = append(audioIDs, *config.audioChannelID)
		}
		rawDump, err = replay.StartRawDump(storage.RawDumpOptions{
			AudioChannelIDs: audioIDs, VideoChannelIDs: config.videoChannelIDs,
		})
		if err != nil {
			return fmt.Errorf("start raw dump: %w", err)
		}
		rawDumpStarted = time.Now()
		defer func() { _ = rawDump.Close() }()
	}
	if err := waitSelectedEncodedFrames(ctx, audioFrames, config.audioChannelID != nil, videos, failures); err != nil {
		return err
	}
	if audio != nil {
		if err := audio.Attach(replay, *config.audioChannelID); err != nil {
			return fmt.Errorf("attach decoded audio: %w", err)
		}
	}
	for _, pair := range videos {
		if err := callWhenIdle(ctx, func() error { return pair.decoded.Attach(replay, pair.channelID) }); err != nil {
			return fmt.Errorf("attach decoded video %d: %w", pair.channelID, err)
		}
	}
	if err := waitSelectedDecodedFrames(ctx, audioFrames, config.audioChannelID != nil, videos, failures); err != nil {
		return err
	}
	if err := verifyRoutes(ctx, replay, videos, failures, config.outputDir); err != nil {
		return err
	}
	if rawDump != nil {
		if config.caseID == "ti-cloud-storage.raw-dump.integration-recovery" {
			_, duplicateErr := replay.StartRawDump(storage.RawDumpOptions{
				AudioChannelIDs: func() []uint8 {
					if config.audioChannelID == nil {
						return nil
					}
					return []uint8{*config.audioChannelID}
				}(),
				VideoChannelIDs: config.videoChannelIDs,
			})
			if !errors.Is(duplicateErr, storage.ErrInUse) {
				return fmt.Errorf("duplicate raw dump start must return ErrInUse: %w", duplicateErr)
			}
			if pauseErr := callWhenIdle(ctx, replay.Pause); pauseErr != nil {
				return fmt.Errorf("pause replay during raw dump: %w", pauseErr)
			}
			if resumeErr := callWhenIdle(ctx, replay.Resume); resumeErr != nil {
				return fmt.Errorf("resume replay during raw dump: %w", resumeErr)
			}
		}
		remaining := time.Duration(config.rawDumpSeconds)*time.Second - time.Since(rawDumpStarted)
		if remaining > 0 {
			select {
			case <-time.After(remaining):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		archive, stopErr := rawDump.Stop()
		if stopErr != nil {
			return fmt.Errorf("stop raw dump: %w", stopErr)
		}
		fmt.Printf("raw dump capture_id=%s path=%s size=%d sha256=%s duration=%s complete=%t empty=%t\n",
			archive.CaptureID, archive.Path, archive.Size, archive.SHA256,
			archive.CapturedDuration, archive.CaptureComplete, archive.Empty)
		if config.rawDumpCopyTo != "" {
			if err := copyRawDump(archive.Path, config.rawDumpCopyTo); err != nil {
				return err
			}
			fmt.Printf("raw dump copy path=%s\n", config.rawDumpCopyTo)
		}
		if config.caseID == "ti-cloud-storage.raw-dump.integration-recovery" {
			repeated, repeatedErr := rawDump.Stop()
			if repeatedErr != nil || repeated != archive {
				return fmt.Errorf("repeated raw dump stop changed terminal result: %w", repeatedErr)
			}
		}
	}
	if config.uploadLogs {
		logID, uploadErr := client.UploadLogs()
		if uploadErr != nil {
			return fmt.Errorf("upload logs: %w", uploadErr)
		}
		fmt.Printf("log_id=%s\n", logID)
	}
	if err := callWhenIdle(ctx, replay.Pause); err != nil {
		return fmt.Errorf("pause replay: %w", err)
	}
	if len(videos) > 0 {
		image, err := videos[0].decoded.TakeSnapshot()
		if err != nil {
			return fmt.Errorf("paused retained-frame snapshot: %w", err)
		}
		target := filepath.Join(config.outputDir, "ti-cloud-storage-paused-snapshot.jpg")
		if err := saveTemporaryMedia(image.Path, target, []byte{0xff, 0xd8}, 0); err != nil {
			return errors.Join(err, image.Delete())
		}
		if err := image.Delete(); err != nil {
			return err
		}
		if err := recordMediaDeletion(image.Path, target); err != nil {
			return err
		}
	}
	if err := callWhenIdle(ctx, replay.Resume); err != nil {
		return fmt.Errorf("resume replay: %w", err)
	}
	for index := range videos {
		pair := &videos[index]
		recording, startErr := replay.StartRecording(storage.StartRecordingOptions{
			VideoChannelID: pair.channelID, AudioChannelID: config.audioChannelID,
		})
		if startErr != nil {
			return fmt.Errorf("start replay recording channel %d: %w", pair.channelID, startErr)
		}
		// Output callbacks have their own asynchronous mailboxes. Replace the
		// encoded observer after Start: only the new binding can prove that a
		// source admission included this recording, even when old callbacks lag.
		waitErr := observeRecordingVideo(ctx, pair.frames, failures, func(fresh *frameSignals) error {
			closeCtx, cancelClose := context.WithTimeout(ctx, resourceCloseTimeout)
			defer cancelClose()
			if closeErr := closeEventually(closeCtx, pair.encoded.Close); closeErr != nil {
				return closeErr
			}
			pair.encoded = nil
			observer, createErr := createEncodedVideoOutput(fresh, failures, pair.channelID)
			if createErr != nil {
				return createErr
			}
			pair.frames, pair.encoded = fresh, observer
			return callWhenIdle(ctx, func() error { return observer.Attach(replay, pair.channelID) })
		})
		if waitErr == nil && config.audioChannelID != nil {
			// This binding begins after the observed video anchor. Runtime
			// enqueues recording media before dispatching the Output callback.
			waitErr = observeRecordingAudio(ctx, failures, func(fresh *frameSignal) error {
				closeCtx, cancelClose := context.WithTimeout(ctx, resourceCloseTimeout)
				defer cancelClose()
				if closeErr := closeEventually(closeCtx, encodedAudio.Close); closeErr != nil {
					return closeErr
				}
				encodedAudio = nil
				audioFrames.encodedAudio = fresh
				observer, createErr := createEncodedAudioOutput(audioFrames, failures)
				if createErr != nil {
					return createErr
				}
				encodedAudio = observer
				return callWhenIdle(ctx, func() error { return observer.Attach(replay, *config.audioChannelID) })
			})
		}
		if waitErr != nil {
			file, stopErr := recording.Stop()
			if file.Path != "" {
				stopErr = errors.Join(stopErr, file.Delete())
			}
			return fmt.Errorf("wait for channel %d recording frames: %w", pair.channelID, errors.Join(waitErr, stopErr))
		}
		replayRecording, stopErr := recording.Stop()
		if stopErr != nil {
			if replayRecording.Path != "" {
				stopErr = errors.Join(stopErr, replayRecording.Delete())
			}
			return fmt.Errorf("stop replay recording channel %d: %w", pair.channelID, stopErr)
		}
		if saveErr := saveTemporaryMedia(replayRecording.Path, filepath.Join(config.outputDir, fmt.Sprintf("ti-cloud-storage-replay-recording-channel-%d.mp4", pair.channelID)), []byte("ftyp"), 4); saveErr != nil {
			return errors.Join(saveErr, replayRecording.Delete())
		}
		if deleteErr := replayRecording.Delete(); deleteErr != nil {
			return fmt.Errorf("delete temporary replay recording: %w", deleteErr)
		}
		if err := recordMediaDeletion(replayRecording.Path, filepath.Join(config.outputDir, fmt.Sprintf("ti-cloud-storage-replay-recording-channel-%d.mp4", pair.channelID))); err != nil {
			return err
		}
		snapshot, snapshotErr := takeSnapshotWhenReady(ctx, pair.decoded.TakeSnapshot, pair.frames.video, failures)
		if snapshotErr != nil {
			return fmt.Errorf("take channel %d snapshot: %w", pair.channelID, snapshotErr)
		}
		if saveErr := saveTemporaryMedia(snapshot.Path, filepath.Join(config.outputDir, fmt.Sprintf("ti-cloud-storage-snapshot-channel-%d.jpg", pair.channelID)), []byte{0xff, 0xd8}, 0); saveErr != nil {
			return errors.Join(saveErr, snapshot.Delete())
		}
		if deleteErr := snapshot.Delete(); deleteErr != nil {
			return fmt.Errorf("delete temporary snapshot: %w", deleteErr)
		}
		if err := recordMediaDeletion(snapshot.Path, filepath.Join(config.outputDir, fmt.Sprintf("ti-cloud-storage-snapshot-channel-%d.jpg", pair.channelID))); err != nil {
			return err
		}
		fmt.Printf("consumed video channel %d\n", pair.channelID)
	}
	// The headless callback output proves decoded audio delivery. Detach it before
	// playback-rate verification so the decoded video self-clock owns cadence.
	if audio != nil && len(videos) > 0 {
		if err := audio.Detach(); err != nil {
			return fmt.Errorf("detach decoded audio before playback-rate verification: %w", err)
		}
	}
	seekTarget := selected.StartTime.Add(selected.EndTime.Sub(selected.StartTime) / 5)
	if err := replay.Seek(seekTarget); err != nil {
		return fmt.Errorf("seek replay: %w", err)
	}
	progressFrames := audioFrames.audio
	progressName := "audio"
	if len(videos) > 0 {
		progressFrames = videos[0].frames.video
		progressName = fmt.Sprintf("video channel %d", videos[0].channelID)
	}
	slowPlaybackBaseline := progressFrames.count.Load()
	if err := replay.SetSpeed(storage.ReplaySpeed0_5x); err != nil {
		return fmt.Errorf("set replay speed: %w", err)
	}
	if replay.Speed() != storage.ReplaySpeed0_5x {
		return errors.New("replay speed cache did not update")
	}
	if err := waitFrameAfter(
		ctx, "wait for slow playback "+progressName, progressFrames, slowPlaybackBaseline, failures,
	); err != nil {
		return err
	}
	normalPlaybackBaseline := progressFrames.count.Load()
	if err := replay.SetSpeed(storage.ReplaySpeed1x); err != nil {
		return fmt.Errorf("restore replay speed: %w", err)
	}
	if replay.Speed() != storage.ReplaySpeed1x {
		return errors.New("replay speed cache did not restore")
	}
	if err := waitFrameAfter(
		ctx, "wait for restored playback "+progressName, progressFrames, normalPlaybackBaseline, failures,
	); err != nil {
		return err
	}
	if _, _, err := replay.CurrentTime(); err != nil {
		return fmt.Errorf("read replay time: %w", err)
	}

	if err := waitReplayTerminal(ctx, terminal, failures); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			currentTime, present, currentTimeErr := replay.CurrentTime()
			if currentTimeErr == nil && present {
				return fmt.Errorf(
					"%w (source progress %s of %s)", err,
					currentTime.Sub(selected.StartTime), selected.EndTime.Sub(selected.StartTime),
				)
			}
		}
		return err
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), resourceCloseTimeout)
	defer closeCancel()
	if err := closeReplayResources(closeCtx); err != nil {
		return fmt.Errorf("close replay resources before export: %w", err)
	}

	if len(videos) == 0 {
		return cleanup()
	}
	var retainedReport storage.ExportReport
	fullExportProofs := make([]map[string]any, 0, len(videos))
	for index, pair := range videos {
		channelID := pair.channelID
		exportStart, exportEnd := selected.StartTime, selected.EndTime
		if index > 0 && exportEnd.After(exportStart.Add(5*time.Second)) {
			exportEnd = exportStart.Add(5 * time.Second)
		}
		exportCtx, cancelExport := context.WithTimeout(ctx, operationTimeout)
		exportTask, exportErr := client.ExportRecording(exportCtx, deviceID, storage.ExportOptions{
			StartTime: exportStart, EndTime: exportEnd,
			VideoChannelID: channelID, AudioChannelID: config.audioChannelID,
			OnProgress: func(progress storage.ExportProgress) {
				fmt.Printf("export channel=%d progress %.3f covered=%s\n", channelID, progress.Fraction, progress.CoveredDuration)
			},
			OnRecordingGap: func(gap storage.RecordingGap) {
				fmt.Printf("export channel=%d gap %s..%s tracks=%v reasons=%v\n", channelID, gap.Range.StartTime, gap.Range.EndTime, gap.Tracks, gap.Reasons)
			},
		})
		if exportErr != nil {
			cancelExport()
			return fmt.Errorf("start channel %d range export: %w", channelID, exportErr)
		}
		exported, waitErr := exportTask.Wait()
		cancelExport()
		fmt.Printf("export channel=%d report complete=%t termination=%d covered=%s gaps=%d unprocessed=%d cause=%v\n",
			channelID, exported.Report.Complete, exported.Report.Termination, exported.Report.CoveredDuration,
			len(exported.Report.Gaps), len(exported.Report.UnprocessedRanges), exported.Report.Cause)
		if waitErr != nil {
			if exported.File != nil {
				waitErr = errors.Join(waitErr, exported.File.Delete())
			}
			return fmt.Errorf("export channel %d recording range: %w", channelID, waitErr)
		}
		if progress := exportTask.Progress().Fraction; progress < 0 || progress > 1 || (exported.Report.Complete && progress != 1) {
			progressErr := fmt.Errorf("export channel %d returned inconsistent progress %.3f (complete=%t)", channelID, progress, exported.Report.Complete)
			if exported.File != nil {
				progressErr = errors.Join(progressErr, exported.File.Delete())
			}
			return progressErr
		}
		if exported.File == nil {
			return fmt.Errorf("successful channel %d export returned no file", channelID)
		}
		if !exported.Report.Complete || exported.Report.Termination != storage.ExportExhausted ||
			len(exported.Report.UnprocessedRanges) != 0 || exported.Report.CoveredDuration <= 0 {
			return errors.Join(
				fmt.Errorf("channel %d full export did not exhaust complete coverage", channelID),
				exported.File.Delete(),
			)
		}
		fullName := fmt.Sprintf("ti-cloud-storage-range-export-channel-%d.mp4", channelID)
		if saveErr := saveTemporaryMedia(exported.File.Path, filepath.Join(config.outputDir, fullName), []byte("ftyp"), 4); saveErr != nil {
			return errors.Join(saveErr, exported.File.Delete())
		}
		if deleteErr := exported.File.Delete(); deleteErr != nil {
			return fmt.Errorf("delete temporary range export: %w", deleteErr)
		}
		if err := recordMediaDeletion(exported.File.Path, filepath.Join(config.outputDir, fullName)); err != nil {
			return err
		}
		fullExportProofs = append(fullExportProofs, map[string]any{
			"channel_id": int(channelID), "complete": true, "termination": "EXHAUSTED",
			"unprocessed_ranges": 0, "saved_name": fullName, "source_deleted": true,
		})
		if index == 0 {
			retainedReport = exported.Report
		}
	}

	mediaTail := selected
	gapTail := selected
	emptyStart, emptyEnd := gapTail.EndTime, gapTail.EndTime.Add(time.Minute)
	queryCtx, cancelQuery = context.WithTimeout(ctx, operationTimeout)
	following, err := client.ListRecordings(queryCtx, deviceID, emptyStart, emptyEnd)
	cancelQuery()
	if err != nil {
		return fmt.Errorf("confirm empty window after recording tail: %w", err)
	}
	if len(following) > 0 {
		gapTail = newestFirstRecordingRanges(following)[0]
		emptyStart, emptyEnd = gapTail.EndTime, gapTail.EndTime.Add(time.Minute)
		queryCtx, cancelQuery = context.WithTimeout(ctx, operationTimeout)
		following, err = client.ListRecordings(queryCtx, deviceID, emptyStart, emptyEnd)
		cancelQuery()
		if err != nil {
			return fmt.Errorf("confirm shifted empty window after recording tail: %w", err)
		}
	}
	if len(following) != 0 {
		return errors.New("partial export fixture needs a confirmed empty following minute")
	}
	partialStart := mediaTail.EndTime.Add(-12 * time.Second)
	if partialStart.Before(mediaTail.StartTime) {
		partialStart = mediaTail.StartTime
	}
	if !partialStart.Before(mediaTail.EndTime) {
		return errors.New("partial export fixture has no valid recorded tail")
	}
	partialChannel := videos[0].channelID
	partialCtx, cancelPartial := context.WithTimeout(ctx, operationTimeout)
	partialTask, err := client.ExportRecording(partialCtx, deviceID, storage.ExportOptions{
		StartTime: partialStart, EndTime: emptyEnd, VideoChannelID: partialChannel,
	})
	if err != nil {
		cancelPartial()
		return fmt.Errorf("start partial export for channel %d: %w", partialChannel, err)
	}
	partial, err := partialTask.Wait()
	cancelPartial()
	if err != nil {
		if partial.File != nil {
			err = errors.Join(err, partial.File.Delete())
		}
		return fmt.Errorf("wait for partial export: %w", err)
	}
	if partial.File == nil {
		return errors.New("successful partial export returned no file")
	}
	if partial.Report.Complete || partial.Report.Termination != storage.ExportExhausted ||
		len(partial.Report.Segments) == 0 || len(partial.Report.Gaps) == 0 ||
		len(partial.Report.UnprocessedRanges) != 0 || partial.Report.CoveredDuration <= 0 ||
		partialTask.Progress().Fraction != 1 {
		return errors.Join(
			errors.New("partial export did not exhaust the recorded tail and confirmed empty window"),
			partial.File.Delete(),
		)
	}
	partialName := fmt.Sprintf("ti-cloud-storage-partial-export-channel-%d.mp4", partialChannel)
	if err := saveTemporaryMedia(partial.File.Path, filepath.Join(config.outputDir, partialName), []byte("ftyp"), 4); err != nil {
		return errors.Join(err, partial.File.Delete())
	}
	if err := partial.File.Delete(); err != nil {
		return fmt.Errorf("delete temporary partial export: %w", err)
	}
	if err := recordMediaDeletion(partial.File.Path, filepath.Join(config.outputDir, partialName)); err != nil {
		return err
	}
	exportProof, err := json.Marshal(map[string]any{
		"full": map[string]any{"status": "passed", "exports": fullExportProofs},
		"partial": map[string]any{
			"status": "passed", "complete": false, "termination": "EXHAUSTED",
			"segments": len(partial.Report.Segments), "gaps": len(partial.Report.Gaps),
			"unprocessed_ranges": 0, "confirmed_empty_window": true,
			"video_channel_id": int(partialChannel), "audio_channel_selected": false,
			"saved_name": partialName, "source_deleted": true,
		},
	})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(config.outputDir, "export-proof.json"), append(exportProof, '\n'), 0600); err != nil {
		return err
	}
	retainedRange, available := coveredExportRange(retainedReport)
	if !available {
		return cleanup()
	}

	// Select at most five seconds confirmed by the public report, even for partial output.
	// Collect this completed task only after Client.Close; check its own report again.
	completed := make(chan struct{}, 1)
	retainedCtx, cancelRetained := context.WithTimeout(ctx, operationTimeout)
	defer cancelRetained()
	retainedTask, err := client.ExportRecording(retainedCtx, deviceID, storage.ExportOptions{
		StartTime: retainedRange.StartTime, EndTime: retainedRange.EndTime,
		VideoChannelID: videos[0].channelID, AudioChannelID: config.audioChannelID,
		OnProgress: func(progress storage.ExportProgress) {
			if progress.Fraction == 1 {
				select {
				case completed <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		return fmt.Errorf("start retained export: %w", err)
	}
	select {
	case <-completed:
	case <-retainedCtx.Done():
		cancelErr := retainedTask.Cancel()
		partial, waitErr := retainedTask.Wait()
		if partial.File != nil {
			waitErr = errors.Join(waitErr, partial.File.Delete())
		}
		return fmt.Errorf("wait for retained export completion: %w", errors.Join(retainedCtx.Err(), cancelErr, waitErr))
	}
	if err := cleanup(); err != nil {
		cancelErr := retainedTask.Cancel()
		partial, waitErr := retainedTask.Wait()
		if partial.File != nil {
			waitErr = errors.Join(waitErr, partial.File.Delete())
		}
		return errors.Join(err, cancelErr, waitErr)
	}
	retained, err := retainedTask.Wait()
	if err != nil || retained.File == nil || !retained.Report.Complete {
		if retained.File != nil {
			err = errors.Join(err, retained.File.Delete())
		}
		return fmt.Errorf("collect completed export after client close: %w",
			errors.Join(err, errors.New("complete MP4 required")))
	}
	if err := saveTemporaryMedia(retained.File.Path,
		filepath.Join(config.outputDir, fmt.Sprintf("ti-cloud-storage-export-after-close-channel-%d.mp4", videos[0].channelID)), []byte("ftyp"), 4); err != nil {
		return errors.Join(err, retained.File.Delete())
	}
	copied, err := retainedTask.Wait()
	if err != nil || copied.File == nil || copied.File.Path != retained.File.Path {
		err = errors.Join(err, retained.File.Delete())
		if copied.File != nil && copied.File.Path != retained.File.Path {
			err = errors.Join(err, copied.File.Delete())
		}
		return errors.Join(errors.New("repeated Wait changed the completed export file"), err)
	}
	if err := retained.File.Delete(); err != nil {
		return fmt.Errorf("delete export after client close: %w", err)
	}
	if err := copied.File.Delete(); err != nil {
		return fmt.Errorf("delete copied export result: %w", err)
	}
	if err := recordMediaDeletion(retained.File.Path, filepath.Join(config.outputDir, fmt.Sprintf("ti-cloud-storage-export-after-close-channel-%d.mp4", videos[0].channelID))); err != nil {
		return err
	}
	fmt.Println("completed export collected, saved and deleted after client close")
	return nil
}

// Choose from published segments, excluding every reported selected-track gap.
func coveredExportRange(report storage.ExportReport) (storage.RecordingRange, bool) {
	var best storage.RecordingRange
	consider := func(start, end time.Time) {
		if end.After(start.Add(5 * time.Second)) {
			end = start.Add(5 * time.Second)
		}
		if end.Sub(start) > best.EndTime.Sub(best.StartTime) {
			best = storage.RecordingRange{StartTime: start, EndTime: end}
		}
	}
	gapIndex := 0
	for _, segment := range report.Segments {
		start, end := segment.SourceRange.StartTime, segment.SourceRange.EndTime
		if start.Before(report.RequestedRange.StartTime) {
			start = report.RequestedRange.StartTime
		}
		if end.After(report.RequestedRange.EndTime) {
			end = report.RequestedRange.EndTime
		}
		for gapIndex < len(report.Gaps) && !report.Gaps[gapIndex].Range.EndTime.After(start) {
			gapIndex++
		}
		for i := gapIndex; i < len(report.Gaps) && report.Gaps[i].Range.StartTime.Before(end); i++ {
			gap := report.Gaps[i].Range
			if gap.StartTime.After(start) {
				consider(start, gap.StartTime)
			}
			if gap.EndTime.After(start) {
				start = gap.EndTime
			}
		}
		consider(start, end)
		if best.EndTime.Sub(best.StartTime) == 5*time.Second {
			return best, true
		}
	}
	return best, best.EndTime.After(best.StartTime)
}

func parseConfig() (cloudStorageConfig, error) {
	var endpoint, cacheDir, outputDir string
	var startMS, endMS int64
	var audioChannelID optionalUintFlag
	var videoChannelIDs uintListFlag
	var noReceiveAudio, noReceiveVideo bool
	var rawDumpSeconds uint
	var rawDump, uploadLogs bool
	var rawDumpCopyTo, caseID string
	flag.StringVar(&endpoint, "endpoint", "", "Ti Cloud Storage endpoint")
	flag.StringVar(&cacheDir, "cache-dir", "", "absolute writable SDK work directory")
	flag.StringVar(&outputDir, "output-dir", "", "absolute application-owned output directory")
	flag.Int64Var(&startMS, "start-ms", -1, "recording query start time in Unix milliseconds")
	flag.Int64Var(&endMS, "end-ms", -1, "recording query end time in Unix milliseconds")
	flag.Var(&audioChannelID, "audio-channel-id", "recorded audio channel ID")
	flag.Var(&videoChannelIDs, "video-channel-id", "recorded video channel ID; repeat up to three times")
	flag.BoolVar(&noReceiveAudio, "no-receive-audio", false, "do not consume audio")
	flag.BoolVar(&noReceiveVideo, "no-receive-video", false, "do not consume video")
	flag.BoolVar(&rawDump, "raw-dump", false, "capture selected raw objects and encoded inputs")
	flag.UintVar(&rawDumpSeconds, "raw-dump-seconds", 10, "capture selected raw objects and encoded inputs for this many seconds")
	flag.StringVar(&rawDumpCopyTo, "raw-dump-copy-to", "", "copy the stopped diagnostic ZIP before upload")
	flag.BoolVar(&uploadLogs, "upload-logs", false, "upload logs and the stopped raw dump attachment")
	flag.StringVar(&caseID, "case-id", "", "ti-cloud-storage.raw-dump.smoke-upload or ti-cloud-storage.raw-dump.integration-recovery")
	flag.Parse()
	if caseID != "" {
		if caseID != "ti-cloud-storage.raw-dump.smoke-upload" && caseID != "ti-cloud-storage.raw-dump.integration-recovery" {
			return cloudStorageConfig{}, fmt.Errorf("unknown --case-id %q", caseID)
		}
		rawDump, uploadLogs = true, true
	}
	if noReceiveAudio && audioChannelID.set {
		return cloudStorageConfig{}, errors.New("--no-receive-audio conflicts with --audio-channel-id")
	}
	if noReceiveVideo && len(videoChannelIDs) > 0 {
		return cloudStorageConfig{}, errors.New("--no-receive-video conflicts with --video-channel-id")
	}
	if !audioChannelID.set {
		audioChannelID.value = 0
	}
	if len(videoChannelIDs) == 0 && !noReceiveVideo {
		videoChannelIDs = append(videoChannelIDs, 1)
	}
	seen := make(map[uint]bool, len(videoChannelIDs))
	for _, channelID := range videoChannelIDs {
		if channelID > 255 || seen[channelID] {
			return cloudStorageConfig{}, errors.New("video channel IDs must be distinct values from 0 through 255")
		}
		seen[channelID] = true
	}
	if !filepath.IsAbs(cacheDir) || !filepath.IsAbs(outputDir) || startMS < 0 || startMS >= endMS ||
		(!noReceiveAudio && audioChannelID.value > 255) || len(videoChannelIDs) > 3 || rawDumpSeconds == 0 || rawDumpSeconds > 300 ||
		(rawDumpCopyTo != "" && (!rawDump || !filepath.IsAbs(rawDumpCopyTo))) {
		return cloudStorageConfig{}, errors.New("absolute --cache-dir/--output-dir, a valid --start-ms/--end-ms window, optional audio, and up to three distinct 0..255 video channel IDs are required")
	}
	var resolvedAudioID *uint8
	if !noReceiveAudio {
		value := uint8(audioChannelID.value)
		resolvedAudioID = &value
	}
	resolvedVideoIDs := make([]uint8, len(videoChannelIDs))
	for index, value := range videoChannelIDs {
		resolvedVideoIDs[index] = uint8(value)
	}
	return cloudStorageConfig{
		endpoint: endpoint, cacheDir: filepath.Clean(cacheDir), outputDir: filepath.Clean(outputDir),
		startTime: time.UnixMilli(startMS).UTC(), endTime: time.UnixMilli(endMS).UTC(),
		audioChannelID: resolvedAudioID, videoChannelIDs: resolvedVideoIDs,
		rawDumpSeconds: rawDumpSeconds,
		rawDump:        rawDump, rawDumpCopyTo: rawDumpCopyTo, uploadLogs: uploadLogs, caseID: caseID,
	}, nil
}

func copyRawDump(sourcePath, destinationPath string) error {
	if !filepath.IsAbs(destinationPath) {
		return errors.New("--raw-dump-copy-to must be absolute")
	}
	if err := os.MkdirAll(filepath.Dir(destinationPath), 0o755); err != nil {
		return err
	}
	source, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer source.Close()
	destination, err := os.OpenFile(destinationPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(destination, source)
	closeErr := destination.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(destinationPath)
	}
	return errors.Join(copyErr, closeErr)
}

func newestFirstRecordingRanges(input []storage.RecordingRange) []storage.RecordingRange {
	result := append([]storage.RecordingRange(nil), input...)
	sort.Slice(result, func(left, right int) bool {
		if result[left].EndTime.Equal(result[right].EndTime) {
			return result[left].StartTime.After(result[right].StartTime)
		}
		return result[left].EndTime.After(result[right].EndTime)
	})
	return result
}

func createAudioOutputs(frames *frameSignals, failures chan<- error) (*storage.AudioOutput, *storage.EncodedAudioOutput, error) {
	onError := func(err error) { notifyError(failures, err) }
	audio, err := storage.NewAudioOutput(storage.AudioOutputOptions{OnFrame: func(storage.AudioFrame) { frames.audio.notify() }, OnError: onError})
	if err != nil {
		return nil, nil, err
	}
	encodedAudio, err := createEncodedAudioOutput(frames, failures)
	if err != nil {
		_ = audio.Close()
		return nil, nil, err
	}
	return audio, encodedAudio, nil
}

func createEncodedAudioOutput(frames *frameSignals, failures chan<- error) (*storage.EncodedAudioOutput, error) {
	return storage.NewEncodedAudioOutput(storage.EncodedAudioOutputOptions{
		OnFrame: func(storage.EncodedAudioFrame) { frames.encodedAudio.notify() },
		OnError: func(err error) { notifyError(failures, err) },
	})
}

func createVideoOutputs(channelID uint8, failures chan<- error) (videoOutputPair, error) {
	frames := newFrameSignals()
	onError := func(err error) { notifyError(failures, fmt.Errorf("video channel %d: %w", channelID, err)) }
	video, err := storage.NewVideoOutput(storage.VideoOutputOptions{OnFrame: func(storage.VideoFrame) { frames.video.notify() }, OnError: onError})
	if err != nil {
		return videoOutputPair{}, err
	}
	encodedVideo, err := createEncodedVideoOutput(frames, failures, channelID)
	if err != nil {
		_ = video.Close()
		return videoOutputPair{}, err
	}
	return videoOutputPair{channelID: channelID, decoded: video, encoded: encodedVideo, frames: frames}, nil
}

func createEncodedVideoOutput(frames *frameSignals, failures chan<- error, channelID uint8) (*storage.EncodedVideoOutput, error) {
	return storage.NewEncodedVideoOutput(storage.EncodedVideoOutputOptions{
		OnFrame: func(frame storage.EncodedVideoFrame) {
			frames.encodedVideo.notify()
			if frame.KeyFrame {
				frames.encodedVideoKeyFrame.notify()
			}
		},
		OnError: func(err error) { notifyError(failures, fmt.Errorf("video channel %d: %w", channelID, err)) },
	})
}

// Each replacement is retained by the caller's existing resource owner before
// Attach. A failed replacement or wait therefore follows the same cleanup path.
func observeRecordingVideo(ctx context.Context, previous *frameSignals, failures <-chan error,
	replaceObserver func(*frameSignals) error) error {
	fresh := newFrameSignals()
	fresh.video = previous.video
	baseline := fresh.snapshot()
	if err := replaceObserver(fresh); err != nil {
		return err
	}
	if err := waitVideoRecordingFramesAfter(ctx, fresh, baseline, failures); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-failures:
		return err
	default:
		return nil
	}
}

func observeRecordingAudio(ctx context.Context, failures <-chan error,
	replaceObserver func(*frameSignal) error) error {
	fresh := newFrameSignal()
	if err := replaceObserver(fresh); err != nil {
		return err
	}
	if err := waitFrameAfter(ctx, "recording audio after video anchor", fresh, 0, failures); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-failures:
		return err
	default:
		return nil
	}
}

func waitSelectedEncodedFrames(ctx context.Context, audioFrames *frameSignals, receiveAudio bool, videos []videoOutputPair, failures <-chan error) error {
	if receiveAudio {
		if err := waitFrameAfter(ctx, "encoded audio frame", audioFrames.encodedAudio, 0, failures); err != nil {
			return err
		}
	}
	for _, pair := range videos {
		if err := waitFrameAfter(ctx, fmt.Sprintf("encoded video frame channel %d", pair.channelID), pair.frames.encodedVideo, 0, failures); err != nil {
			return err
		}
	}
	return nil
}

func waitSelectedDecodedFrames(ctx context.Context, audioFrames *frameSignals, receiveAudio bool, videos []videoOutputPair, failures <-chan error) error {
	if receiveAudio {
		if err := waitFrameAfter(ctx, "decoded audio frame", audioFrames.audio, 0, failures); err != nil {
			return err
		}
	}
	for _, pair := range videos {
		if err := waitFrameAfter(ctx, fmt.Sprintf("decoded video frame channel %d", pair.channelID), pair.frames.video, 0, failures); err != nil {
			return err
		}
	}
	return nil
}

func waitVideoRecordingFramesAfter(ctx context.Context, frames *frameSignals, baseline frameSnapshot, failures <-chan error) error {
	if err := waitFrameAfter(ctx, "decoded video frame", frames.video, baseline.video, failures); err != nil {
		return err
	}
	if err := waitFrameAfter(ctx, "encoded video key frame", frames.encodedVideoKeyFrame, baseline.encodedVideoKeyFrame, failures); err != nil {
		return err
	}
	return waitFrameAfter(ctx, "encoded video frame after key frame", frames.encodedVideo, frames.encodedVideo.count.Load(), failures)
}

func waitFrames(ctx context.Context, frames *frameSignals, failures <-chan error) error {
	return waitFramesAfter(ctx, frames, frameSnapshot{}, failures)
}

func waitFramesAfter(ctx context.Context, frames *frameSignals, baseline frameSnapshot, failures <-chan error) error {
	for _, item := range []struct {
		name     string
		signal   *frameSignal
		baseline uint64
	}{
		{"decoded audio frame", frames.audio, baseline.audio},
		{"decoded video frame", frames.video, baseline.video},
		{"encoded audio frame", frames.encodedAudio, baseline.encodedAudio},
		{"encoded video frame", frames.encodedVideo, baseline.encodedVideo},
	} {
		if err := waitFrameAfter(ctx, item.name, item.signal, item.baseline, failures); err != nil {
			return err
		}
	}
	return nil
}

func waitRecordingFramesAfter(ctx context.Context, frames *frameSignals, baseline frameSnapshot, failures <-chan error) error {
	if err := waitFramesAfter(ctx, frames, baseline, failures); err != nil {
		return err
	}
	if err := waitFrameAfter(ctx, "encoded video key frame", frames.encodedVideoKeyFrame, baseline.encodedVideoKeyFrame, failures); err != nil {
		return err
	}
	return waitFrameAfter(ctx, "encoded video frame after key frame", frames.encodedVideo, frames.encodedVideo.count.Load(), failures)
}

func waitFrameAfter(ctx context.Context, name string, signal *frameSignal, baseline uint64, failures <-chan error) error {
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	for signal.count.Load() <= baseline {
		select {
		case <-signal.ready:
		case err := <-failures:
			return fmt.Errorf("%s failed: %w", name, err)
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", name, ctx.Err())
		}
	}
	return nil
}

func takeSnapshotWhenReady(
	ctx context.Context,
	take func() (storage.SnapshotFile, error),
	videoFrames *frameSignal,
	failures <-chan error,
) (storage.SnapshotFile, error) {
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	for {
		baseline := videoFrames.count.Load()
		snapshot, err := take()
		if !errors.Is(err, storage.ErrNoFrame) {
			return snapshot, err
		}
		if err := waitFrameAfter(ctx, "wait for snapshot frame", videoFrames, baseline, failures); err != nil {
			return storage.SnapshotFile{}, err
		}
	}
}

func waitReplayTerminal(ctx context.Context, terminal <-chan error, failures <-chan error) error {
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	select {
	case err := <-terminal:
		if err != nil {
			return fmt.Errorf("replay failed: %w", err)
		}
		return nil
	case err := <-failures:
		return fmt.Errorf("replay output failed: %w", err)
	case <-ctx.Done():
		return fmt.Errorf("wait for replay completion: %w", ctx.Err())
	}
}

func closeEventually(ctx context.Context, closeResource func() error) error {
	return retryWhileInUse(ctx, closeResource)
}

func callWhenIdle(parent context.Context, operation func() error) error {
	ctx, cancel := context.WithTimeout(parent, operationSettleTime)
	defer cancel()
	return retryWhileInUse(ctx, operation)
}

func retryWhileInUse(ctx context.Context, operation func() error) error {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := operation()
		if !errors.Is(err, storage.ErrInUse) {
			return err
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func notifyTerminal(target chan<- error, err error) {
	select {
	case target <- err:
	default:
	}
}

func notifyError(target chan<- error, err error) {
	if err == nil {
		return
	}
	select {
	case target <- err:
	default:
	}
}

func saveTemporaryMedia(sourcePath, destinationPath string, signature []byte, offset int64) (resultErr error) {
	source, err := os.Open(sourcePath)
	if err != nil {
		return fmt.Errorf("open temporary media: %w", err)
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return fmt.Errorf("inspect temporary media: %w", err)
	}
	if info.Size() <= offset+int64(len(signature)) || info.Size() > maximumMediaFileSize {
		return fmt.Errorf("temporary media size %d is outside the supported bound", info.Size())
	}
	header := make([]byte, len(signature))
	if _, err := source.ReadAt(header, offset); err != nil || !equalBytes(header, signature) {
		return errors.New("temporary media header is invalid")
	}
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return err
	}
	destination, err := os.OpenFile(destinationPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create application media: %w", err)
	}
	defer func() {
		if closeErr := destination.Close(); resultErr == nil {
			resultErr = closeErr
		}
		if resultErr != nil {
			_ = os.Remove(destinationPath)
		}
	}()
	written, err := io.Copy(destination, io.LimitReader(source, maximumMediaFileSize+1))
	if err != nil {
		return fmt.Errorf("copy application media: %w", err)
	}
	if written != info.Size() || written > maximumMediaFileSize {
		return errors.New("application media copy was incomplete or exceeded the size bound")
	}
	return destination.Sync()
}

func equalBytes(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

// Observe deletion after the public SDK call; keep the application copy as evidence.
func recordMediaDeletion(sourcePath, savedPath string) error {
	if _, err := os.Stat(sourcePath); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("SDK temporary media remains or cannot be inspected: %s", sourcePath)
	}
	saved, err := os.Open(savedPath)
	if err != nil {
		return err
	}
	defer saved.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(saved, maximumMediaFileSize+1))
	if err != nil {
		return err
	}
	if size <= 0 || size > maximumMediaFileSize {
		return errors.New("saved media size invalid")
	}
	payload, err := json.Marshal(map[string]any{"source_path": sourcePath, "deleted": true,
		"saved_name": filepath.Base(savedPath), "sha256": hex.EncodeToString(hash.Sum(nil)), "bytes": size})
	if err != nil {
		return err
	}
	return os.WriteFile(savedPath+".receipt.json", append(payload, '\n'), 0600)
}

func routeCounts(videos []videoOutputPair) map[string]uint64 {
	counts := map[string]uint64{}
	for _, pair := range videos[:2] {
		counts[fmt.Sprintf("video:%d", pair.channelID)] = pair.frames.video.count.Load()
		counts[fmt.Sprintf("encoded_video:%d", pair.channelID)] = pair.frames.encodedVideo.count.Load()
	}
	return counts
}
func verifyRoutes(ctx context.Context, source *storage.Replay, videos []videoOutputPair, failures <-chan error, output string) error {
	if len(videos) < 2 {
		return nil
	}
	wait := func(before map[string]uint64, first int) error {
		for _, pair := range videos[first:2] {
			if err := waitFrameAfter(ctx, "route decoded progress", pair.frames.video, before[fmt.Sprintf("video:%d", pair.channelID)], failures); err != nil {
				return err
			}
			if err := waitFrameAfter(ctx, "route encoded progress", pair.frames.encodedVideo, before[fmt.Sprintf("encoded_video:%d", pair.channelID)], failures); err != nil {
				return err
			}
		}
		return nil
	}
	commonBefore := routeCounts(videos)
	if err := wait(commonBefore, 0); err != nil {
		return err
	}
	commonAfter := routeCounts(videos)
	first := videos[0]
	if err := callWhenIdle(ctx, first.encoded.Detach); err != nil {
		return err
	}
	if err := callWhenIdle(ctx, first.decoded.Detach); err != nil {
		return err
	}
	isolatedBefore := routeCounts(videos)
	if err := wait(isolatedBefore, 1); err != nil {
		return err
	}
	isolatedAfter := routeCounts(videos)
	for _, name := range []string{fmt.Sprintf("video:%d", first.channelID), fmt.Sprintf("encoded_video:%d", first.channelID)} {
		if isolatedAfter[name] != isolatedBefore[name] {
			return errors.New("detached route continued callbacks")
		}
	}
	if err := callWhenIdle(ctx, func() error { return first.decoded.Attach(source, first.channelID) }); err != nil {
		return err
	}
	if err := callWhenIdle(ctx, func() error { return first.encoded.Attach(source, first.channelID) }); err != nil {
		return err
	}
	restoredBefore := routeCounts(videos)

	if err := wait(restoredBefore, 0); err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{"status": "passed", "ids": []int{int(videos[0].channelID), int(videos[1].channelID)}, "zero_frame_rejected": []int{int(videos[0].channelID), int(videos[1].channelID)},
		"common_before": commonBefore, "common_after": commonAfter, "isolated_before": isolatedBefore, "isolated_after": isolatedAfter, "restored_before": restoredBefore, "restored_after": routeCounts(videos)})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(output, "route-proof.json"), append(payload, '\n'), 0600)
}
