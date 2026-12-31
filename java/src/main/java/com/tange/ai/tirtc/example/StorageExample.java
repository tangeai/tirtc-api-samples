package com.tange.ai.tirtc.example;

import com.tange.ai.tirtc.*;
import com.tange.ai.tirtc.storage.*;
import java.nio.file.*;
import java.time.*;
import java.util.*;
import java.util.concurrent.*;
import java.util.concurrent.atomic.AtomicBoolean;
import static com.tange.ai.tirtc.example.RtcExample.*;

/** Cloud recording query, Replay and independent Export through the public SDK. */
public final class StorageExample {
    private static final class NetworkOperationFailure extends Exception {
        private static final long serialVersionUID=1L;
        final String callsite;
        final TiRtcException error;
        NetworkOperationFailure(String callsite,TiRtcException error) {
            super(error);this.callsite=callsite;this.error=error;
        }
    }
    private static <T> T networkOperation(String callsite,Callable<T> operation) throws Exception {
        try { return operation.call(); }
        catch(Exception original) {
            Throwable cause=original instanceof ExecutionException?original.getCause():original;
            if(cause instanceof TiRtcException) {
                TiRtcException error=(TiRtcException)cause;
                if(error.code()==6009||error.code()==6011||error.code()==6013||error.code()==6018||error.code()==6021||error.code()==6047||error.code()==6084||error.code()==6086||error.code()==6136||error.code()==6137||error.code()==6149)
                    throw new NetworkOperationFailure(callsite,error);
            }
            throw original;
        }
    }
    public static void main(String[] args) throws Exception {
        try { run(args); }
        catch(NetworkOperationFailure failure) {
            // try-with-resources adds suppressed exceptions on release failure.
            // Such a failure must never authorize a replacement session.
            try {
                writeNetworkFailure(Paths.get(required(flags(args),"output-dir")).toAbsolutePath(),failure);
            } catch(Exception evidenceError) {
                failure.addSuppressed(evidenceError);
            }
            throw failure;
        }
    }
    private static void writeNetworkFailure(Path output,NetworkOperationFailure failure) throws Exception {
        if(failure.getSuppressed().length==0) {
            String json="{\"schema\":\"tirtc.headless-network-failure/v1\",\"callsite\":\""+
                failure.callsite+"\",\"public_error\":{\"source\":\"java-public-sdk\",\"code\":"+
                failure.error.code()+"},\"cleanup_complete\":true}\n";
            Files.write(output.resolve("network-failure.json"),json.getBytes(java.nio.charset.StandardCharsets.UTF_8));
        }
    }
    private static void run(String[] args) throws Exception {
        Map<String,String> flags=flags(args);
        applyRawDumpCase(flags, true);
        if(flags.containsKey("help")) { System.out.println("--endpoint --cache-dir --output-dir --start-ms --end-ms --audio-channel-id --video-channel-id [--secondary-video-channel-id ID] [--raw-dump --raw-dump-seconds 10 --raw-dump-copy-to ABSOLUTE_ZIP] [--upload-logs] [--case-id ti-cloud-storage.raw-dump.smoke-upload|ti-cloud-storage.raw-dump.integration-recovery]; credentials/device use TI_CLOUD_STORAGE_* environment"); return; }
        Path output=Paths.get(required(flags,"output-dir")).toAbsolutePath(); Files.createDirectories(output);
        Files.deleteIfExists(output.resolve("network-failure.json"));
        String device=env("TI_CLOUD_STORAGE_DEVICE_ID");
        Instant start=Instant.ofEpochMilli(Long.parseLong(required(flags,"start-ms")));
        Instant end=Instant.ofEpochMilli(Long.parseLong(required(flags,"end-ms")));
        int audioId=Integer.parseInt(required(flags,"audio-channel-id")),videoId=Integer.parseInt(required(flags,"video-channel-id"));
        int secondaryId=Integer.parseInt(flags.getOrDefault("secondary-video-channel-id",Integer.toString(videoId)));
        Frames secondary=new Frames();
        Properties result=new Properties(); Frames frames=new Frames();
        ClientOptions options=options(flags,"TI_CLOUD_STORAGE_APP_ID","TI_CLOUD_STORAGE_ACCESS_KEY_ID","TI_CLOUD_STORAGE_ACCESS_KEY_SECRET");
        ExportTask retainedTask=null;
        try (CloudStorageClient client=new CloudStorageClient(options)) {
            List<RecordingDay> days=networkOperation("cloud.initial_query",() -> client.listRecordingDays(device,start.atZone(ZoneOffset.UTC).toLocalDate(),end.atZone(ZoneOffset.UTC).toLocalDate(),ZoneOffset.UTC).get(90,TimeUnit.SECONDS));
            check(days.stream().anyMatch(RecordingDay::hasRecording),"recording dates present"); result.setProperty("dates","true");
            List<RecordingRange> ranges=networkOperation("cloud.initial_query",() -> client.listRecordings(device,start,end).get(90,TimeUnit.SECONDS));
            check(!ranges.isEmpty(),"recording ranges present"); result.setProperty("ranges","true");
            RecordingRange available=ranges.stream().filter(r -> Duration.between(r.startTime(),r.endTime()).compareTo(Duration.ofSeconds(4))>=0)
                    .findFirst().orElseThrow(() -> new IllegalStateException("fixture needs at least four seconds of continuous recording"));
            // File exports keep their original bounded observation window.
            RecordingRange selected=new RecordingRange(available.startTime(),
                    available.endTime().isAfter(available.startTime().plusSeconds(12))
                            ? available.startTime().plusSeconds(12) : available.endTime());
            RecordingRange playback=playbackRange(available,secondaryId!=videoId);
            AtomicBoolean completed=new AtomicBoolean();
            try (Replay replay=networkOperation("cloud.open_start",() -> client.newReplay(device,new Replay.Listener() {
                public void onCompleted() { completed.set(true); }
                public void onError(TiRtcException error) { frames.error(error); }
            }))) {
                frames.reentry=replay::pause;
                try (VideoOutput video=new VideoOutput(replay,videoId,frames.video());
                     AudioOutput audio=new AudioOutput(replay,audioId,frames.audio());
                     EncodedVideoOutput encodedVideo=new EncodedVideoOutput(replay,videoId,frames.encodedVideo());
                     EncodedAudioOutput encodedAudio=new EncodedAudioOutput(replay,audioId,frames.encodedAudio());
                     VideoOutput secondVideo=secondaryId==videoId?null:new VideoOutput(replay,secondaryId,secondary.video());
                     EncodedVideoOutput secondEncoded=secondaryId==videoId?null:new EncodedVideoOutput(replay,secondaryId,secondary.encodedVideo())) {
                    requireNoFrame(video);if(secondVideo!=null)requireNoFrame(secondVideo);result.setProperty("zeroFrameSnapshot","true");
                    networkOperation("cloud.open_start",() -> { replay.play(playback.startTime(),playback.endTime());return null; });
                    com.tange.ai.tirtc.RawDump rawDump=null;
                    long rawDumpStarted=0;
                    boolean rawDumpEnabled=flags.containsKey("raw-dump")||flags.containsKey("raw-dump-seconds");
                    int rawDumpSeconds=Integer.parseInt(flags.getOrDefault("raw-dump-seconds","10"));
                    if(rawDumpSeconds<=0||rawDumpSeconds>300) throw new IllegalArgumentException("--raw-dump-seconds must be 1..300");
                    if(rawDumpEnabled) {
                        rawDump=replay.startRawDump(new com.tange.ai.tirtc.storage.RawDumpOptions(new int[]{audioId},new int[]{videoId}));
                        rawDumpStarted=System.nanoTime();
                    }
                    await(() -> frames.all() && replay.currentTime().isPresent(),frames,"replay media and playback position");
                    replay.pause(); check(replay.currentTime().isPresent(),"paused replay position");
                    replay.resume();
                    replay.setSpeed(ReplaySpeed.X0_5); check(replay.speed()==ReplaySpeed.X0_5,"half speed selected");
                    final int baseline=frames.v.get();
                    replay.seek(selected.startTime());
                    await(() -> frames.v.get()>baseline,frames,"video after seek at half speed");
                    replay.setSpeed(ReplaySpeed.X1); check(replay.speed()==ReplaySpeed.X1,"normal speed restored");
                    result.setProperty("replayControls","true");
                    if(secondVideo!=null)verifyRoutes(video,encodedVideo,frames,secondary,videoId,secondaryId,() -> {},result);
                    if(rawDump!=null) {
                        if("ti-cloud-storage.raw-dump.integration-recovery".equals(flags.get("case-id"))) {
                            try { replay.startRawDump(new com.tange.ai.tirtc.storage.RawDumpOptions(new int[]{audioId},new int[]{videoId})); throw new IllegalStateException("duplicate raw dump start accepted"); }
                            catch(TiRtcException expected) { check(expected.category()==ErrorCategory.IN_USE,"duplicate raw dump start category"); }
                            replay.pause(); replay.resume(); replay.seek(selected.startTime());
                            final int recoveredBaseline=frames.v.get();
                            await(() -> frames.v.get()>recoveredBaseline&&replay.currentTime().isPresent(),frames,
                                    "raw dump recovery media and playback position");
                        }
                        long remaining=TimeUnit.SECONDS.toNanos(rawDumpSeconds)-(System.nanoTime()-rawDumpStarted);
                        if(remaining>0) TimeUnit.NANOSECONDS.sleep(remaining);
                        RawDumpArchive archive=rawDump.stop();
                        check(Files.isRegularFile(archive.path())&&!archive.captureId().isEmpty()&&!archive.sha256().isEmpty(),"raw dump archive");
                        result.setProperty("rawDumpCaptureId",archive.captureId());
                        result.setProperty("rawDumpPath",archive.path().toString());
                        result.setProperty("rawDumpSha256",archive.sha256());
                        if(flags.containsKey("raw-dump-copy-to")) {
                            Path copy=Paths.get(flags.get("raw-dump-copy-to"));
                            check(copy.isAbsolute(),"--raw-dump-copy-to must be absolute");
                            Files.createDirectories(copy.getParent()); Files.copy(archive.path(),copy,StandardCopyOption.REPLACE_EXISTING);
                            result.setProperty("rawDumpCopyPath",copy.toString());
                        }
                        if("ti-cloud-storage.raw-dump.integration-recovery".equals(flags.get("case-id"))) check(rawDump.stop()==archive,"repeated raw dump stop changed result");
                        rawDump.close();
                    }
                    pauseForInspection(replay,playback,completed,frames);
                    check(replay.currentTime().isPresent(),"paused replay position");
                    try(SnapshotFile file=video.takeSnapshot()) {
                        save(file.path(),output.resolve("ti-cloud-storage-paused-snapshot.jpg"),true);file.delete();check(!Files.exists(file.path()),"paused snapshot deleted");
                    }
                    replay.resume();
                    try (RecordingTask task=replay.startRecording(new com.tange.ai.tirtc.storage.StartRecordingOptions(videoId,audioId))) {
                        final int recordedBaseline=frames.v.get(), audioBaseline=frames.a.get();
                        replay.seek(selected.startTime());
                        await(() -> frames.v.get()>recordedBaseline+15&&frames.a.get()>audioBaseline+15,frames,"replay recording media");
                        try (RecordingFile file=task.stop()) { saveDelete(file,output.resolve("ti-cloud-storage-replay-recording.mp4")); }
                    }
                    try (SnapshotFile file=video.takeSnapshot()) {
                        save(file.path(),output.resolve("ti-cloud-storage-snapshot.jpg"),true); file.delete(); check(!Files.exists(file.path()),"snapshot deleted");
                    }
                    await(completed::get,frames,"natural replay completion");
                    frames.verify(result);
                    replay.stop();
                }
            }
            if(flags.containsKey("upload-logs")) { check(!client.uploadLogs().isEmpty(),"log upload returned identifier"); result.setProperty("uploadLogs","true"); }
            ExportOptions fullOptions=new ExportOptions(selected.startTime(),selected.endTime(),videoId,audioId);
            try (ExportTask task=client.exportRecording(device,fullOptions)) {
                ExportResult full=task.completion().toCompletableFuture().get(90,TimeUnit.SECONDS);
                try (RecordingFile file=full.file()) {
                    ExportReport report=full.report();
                    check(report.complete()&&report.termination()==ExportTermination.EXHAUSTED
                            &&report.unprocessedRanges().isEmpty(),
                            "full export exhausts the requested recording interval");
                    check(task.progress().fraction()==1,"full export final progress");
                    result.setProperty("fullExportComplete",Boolean.toString(report.complete()));
                    result.setProperty("fullExportTermination",report.termination().name());
                    result.setProperty("fullExportUnprocessedRanges",Integer.toString(report.unprocessedRanges().size()));
                    saveDelete(file,output.resolve("ti-cloud-storage-range-export.mp4"));
                }
            }
            // Query beyond the known recording end so earlier test uploads do not fill the gap.
            Instant gapStart=available.endTime(), gapEnd=gapStart.plusSeconds(60);
            List<RecordingRange> following=client.listRecordings(device,gapStart,gapEnd).get(90,TimeUnit.SECONDS);
            // The original query may clip the final recording range at its end argument.
            if(!following.isEmpty()) {
                gapStart=following.stream().map(RecordingRange::endTime).max(Comparator.naturalOrder()).get();
                gapEnd=gapStart.plusSeconds(60);
                following=client.listRecordings(device,gapStart,gapEnd).get(90,TimeUnit.SECONDS);
            }
            check(following.isEmpty(),"partial export fixture needs a confirmed empty following minute");
            Instant partialStart=available.endTime().minusSeconds(12);
            if(partialStart.isBefore(available.startTime())) partialStart=available.startTime();
            result.setProperty("partialGapFixtureConfirmed","true");
            try (ExportTask task=client.exportRecording(device,new ExportOptions(partialStart,gapEnd,videoId,audioId))) {
                ExportResult partial=task.completion().toCompletableFuture().get(90,TimeUnit.SECONDS);
                try (RecordingFile file=partial.file()) {
                    ExportReport report=partial.report();
                    check(!report.complete()&&report.termination()==ExportTermination.EXHAUSTED
                            &&!report.gaps().isEmpty()&&!report.segments().isEmpty()
                            &&report.unprocessedRanges().isEmpty(),
                            "partial export exhausts the recorded tail and confirmed empty window");
                    result.setProperty("partialExportComplete",Boolean.toString(report.complete()));
                    result.setProperty("partialExportTermination",report.termination().name());
                    result.setProperty("partialExportGaps",Integer.toString(report.gaps().size()));
                    result.setProperty("partialExportSegments",Integer.toString(report.segments().size()));
                    result.setProperty("partialExportUnprocessedRanges",Integer.toString(report.unprocessedRanges().size()));
                    saveDelete(file,output.resolve("ti-cloud-storage-partial-export.mp4"));
                }
            }
            retainedTask=client.exportRecording(device,fullOptions);
            // Changing an application view must not alter the task's internal terminal.
            retainedTask.completion().toCompletableFuture().cancel(false);
            retainedTask.completion().toCompletableFuture().complete(null);
            retainedTask.completion().thenRun(() -> {}).toCompletableFuture().get(90,TimeUnit.SECONDS);
            retainedTask.close();
        }
        // The client and task have closed. The result has not yet been retrieved by the application.
        check(retainedTask!=null,"retained export exists");
        ExportResult retained=retainedTask.completion().toCompletableFuture().get(90,TimeUnit.SECONDS);
        try (RecordingFile file=retained.file()) {
            check(retained.report().complete(),"completed export survives client close");
            check(retainedTask.completion().toCompletableFuture().get().file()==file,"completion preserves unique file owner");
            saveDelete(file,output.resolve("ti-cloud-storage-export-after-close.mp4"));
        }
        result.setProperty("exportAfterClose","true"); result.setProperty("filesDeleted","true"); result.setProperty("closed","true"); write(output,result);
    }
    private static void saveDelete(RecordingFile file,Path target) throws Exception {
        save(file.path(),target,false); file.delete(); check(!Files.exists(file.path()),"temporary export or recording deleted");
    }
    static RecordingRange playbackRange(RecordingRange available,boolean multipleRoutes) {
        // A detached route cannot consume source packets already read for the
        // other route. Leave future media for restoration within the same play.
        Instant limit=available.startTime().plusSeconds(multipleRoutes?30:12);
        return new RecordingRange(available.startTime(),available.endTime().isAfter(limit)?limit:available.endTime());
    }
    private static void pauseForInspection(Replay replay,RecordingRange selected,AtomicBoolean completed,Frames frames) throws Exception {
        long deadline=System.nanoTime()+TimeUnit.SECONDS.toNanos(5);
        for(int restartAttempt=0;restartAttempt<2;) {
            try { replay.pause(); return; }
            catch(TiRtcException error) {
                if(error.category()==ErrorCategory.IN_USE&&System.nanoTime()<deadline) {
                    TimeUnit.MILLISECONDS.sleep(10); continue;
                }
                if(error.category()!=ErrorCategory.NOT_STARTED||restartAttempt++!=0) throw error;
            }
            int baseline=frames.v.get();
            completed.set(false);
            replay.play(selected.startTime(),selected.endTime());
            await(() -> frames.v.get()>baseline&&replay.currentTime().isPresent(),frames,"replay restart before paused snapshot");
        }
        throw new IllegalStateException("replay pause recovery exhausted");
    }
}
