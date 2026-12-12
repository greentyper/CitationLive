package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"testing"
	"time"
)

func TestMicrophoneWakeUsesWorkerDuringReconnect(t *testing.T) {
	old := globalCaptureWorker
	t.Cleanup(func() { globalCaptureWorker = old })
	w := &persistentCaptureWorker{running: true, ring: NewAudioRingBuffer(400), subscribers: make(map[uint64]chan captureFrame)}
	globalCaptureWorker = w
	capture, err := openBufferedNativeCapture(micWake{})
	if err != nil {
		t.Fatal(err)
	}
	defer capture.close()
	if capture.worker != w || len(w.subscribers) != 1 {
		t.Fatal("wake opened a separate capture instead of using the reconnecting worker")
	}
}

func TestWakeCannotAcquireControllerDuringPreviousCleanup(t *testing.T) {
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := controller{state: "idle", connectingCancel: cancel}
	if !c.busy() || c.waitForIdle(0) {
		t.Fatal("controller became idle before cleanup finished")
	}
}

func TestMixerDrainStopsWhenOutputCloses(t *testing.T) {
	client, mixer := net.Pipe()
	defer client.Close()
	defer mixer.Close()
	output := &mixerOutput{conn: client, done: make(chan struct{})}
	result := make(chan error, 1)
	go func() { result <- output.finish() }()
	mixer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := io.ReadFull(mixer, make([]byte, 16)); err != nil {
		t.Fatal(err)
	}
	output.close()
	select {
	case err := <-result:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("drain after closing output returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("mixer drain ignored cancellation")
	}
}

func TestMicrophonePreRollAndConnectionBacklogAreContiguous(t *testing.T) {
	old := globalCaptureWorker
	defer func() { globalCaptureWorker = old }()
	w := &persistentCaptureWorker{ring: NewAudioRingBuffer(400), subscribers: make(map[uint64]chan captureFrame), running: true, connected: true}
	globalCaptureWorker = w
	now := monotonicMicros()
	for i := 0; i < 300; i++ {
		frame := make([]byte, 320)
		binary.LittleEndian.PutUint16(frame, uint16(i))
		w.ring.WriteFrame(frame, now-int64(300-i)*10000)
	}
	detected := now - 85000
	capture, err := openBufferedNativeCapture(micWake{wakeHotword, detected})
	if err != nil {
		t.Fatal(err)
	}
	defer capture.close()
	if capture.wakeBoundaryUs != detected || capture.wakeBoundaryUs-capture.uploadAfterUs != 2500000 {
		t.Fatal("wake boundary incorrectly derived from pre-roll length")
	}
	for i := 300; i < 800; i++ {
		frame := make([]byte, 320)
		binary.LittleEndian.PutUint16(frame, uint16(i))
		for _, sub := range w.subscribers {
			sub <- captureFrame{data: frame, timestamp: now + int64(i-300)*10000}
		}
	}
	for i := 0; i < 800; i++ {
		frame, _, err := capture.read()
		if err != nil || int(binary.LittleEndian.Uint16(frame)) != i {
			t.Fatalf("missing/reordered frame %d: %v", i, err)
		}
	}
}

func TestMicrophoneIdentifiesFramesOverlappingHotwordCue(t *testing.T) {
	const cueStart, cueEnd = 1000000, 1900000
	if wakeCueOverlapsFrame(true, cueStart-10000, cueStart, cueStart, cueEnd) {
		t.Fatal("playing the cue marked buffered speech captured before it")
	}
	if !wakeCueOverlapsFrame(false, cueStart+20000, cueEnd, cueStart, cueEnd) {
		t.Fatal("buffered cue audio lost timestamp protection")
	}
}

func TestNativeWakeOpensForBriefSpeech(t *testing.T) {
	gate := newNativeActivityGate()
	gate.markWakeBoundary()
	gate.quickWakeUntil = 80
	for i := 0; i < 10; i++ {
		if gate.observeWithWakeCue(voiceFixture(140), "listening", true).start {
			t.Fatal("low, periodic cue echo opened the microphone request")
		}
	}
	voice := voiceFixture(16)
	for i := 0; i < len(voice)/2; i++ {
		sample := int16(binary.LittleEndian.Uint16(voice[i*2:]))
		harmonic := int16(15 * math.Sin(2*math.Pi*1000*float64(i)/16000))
		binary.LittleEndian.PutUint16(voice[i*2:], uint16(150+sample+harmonic))
	}
	for i := 1; i <= 7; i++ {
		event := gate.observeWithWakeCue(voice, "listening", true)
		if event.start != (i == 7) {
			t.Fatalf("short speech activity start=%v at frame %d", event.start, i)
		}
	}
}

func TestMicrophoneFollowUpUsesMonotonicMicroseconds(t *testing.T) {
	const nowUs int64 = 987654321000
	if got := followUpDelay(nowUs, nowUs+300000); got != 400*time.Millisecond {
		t.Fatalf("guard delay = %s, want 400ms", got)
	}
	if got := followUpDelay(nowUs, nowUs+2000000); got < 2*time.Second {
		t.Fatalf("long playback guard truncated: %s", got)
	}
}

func TestMicrophoneDiagnosticRetainsBeginningOfLongUtterance(t *testing.T) {
	resetVoiceQueryBuffer()
	defer resetVoiceQueryBuffer()
	first := voiceFixture(200)
	appendVoiceQueryFrame(first)
	for i := 0; i < 3000; i++ {
		appendVoiceQueryFrame(voiceFixture(0))
	}
	pcm := takeVoiceQueryPCM()
	if len(pcm) != 3001*320 || !bytes.Equal(pcm[:320], first) {
		t.Fatal("beginning of long command was overwritten")
	}
}

func TestMicrophoneLongCommandNotCutAtFifteenSeconds(t *testing.T) {
	g := newNativeActivityGate()
	for i := 0; i < 4500; i++ {
		if g.observe(voiceFixture(100), "listening").end {
			t.Fatalf("continuous command cut at %d ms", i*10)
		}
	}
	ended := false
	for i := 0; i < 150; i++ {
		ended = g.observe(voiceFixture(0), "listening").end || ended
	}
	if !ended {
		t.Fatal("command did not end after silence")
	}
}

func TestMicrophoneCalibrationCannotChangeCaptureGate(t *testing.T) {
	old := currentVoiceProfile()
	defer setCurrentVoiceProfile(old)
	setCurrentVoiceProfile(nil)
	baseline := newNativeActivityGate()
	setCurrentVoiceProfile(&voiceProfile{Frames: 100, NoiseFloor: 100, QuietRMS: 500, SpeechRMS: 1000})
	calibrated := newNativeActivityGate()
	if calibrated.profile != nil || calibrated.threshold != baseline.threshold {
		t.Fatal("saved speaker calibration still controls capture")
	}
}

func TestMicrophoneProviderHallucinationDoesNotAuthorizeMusic(t *testing.T) {
	for _, text := range []string{"Spotify", "спотифай"} {
		if spokenMusicIntent(text) || literalMusicFields(M{}, text)["validation_error"] == nil {
			t.Fatalf("service name %q authorized playback", text)
		}
	}
}

func TestMicrophoneSayRequestDoesNotAuthorizeBroadcast(t *testing.T) {
	for _, text := range []string{"Эй Google скажи тест", "повтори слово", "say hello"} {
		if spokenBroadcastIntent(text) {
			t.Fatalf("ordinary speech became broadcast: %q", text)
		}
	}
	for _, text := range []string{"broadcast dinner is ready", "скажи на весь дом ужин готов"} {
		if !spokenBroadcastIntent(text) {
			t.Fatalf("explicit broadcast rejected: %q", text)
		}
	}
}

func TestMicrophoneResumedWordAtEndpointStaysInTurn(t *testing.T) {
	for silence := 64; silence < 70; silence++ {
		g := newNativeActivityGate()
		for i := 0; i < 30; i++ {
			g.observe(voiceFixture(40), "listening")
		}
		for i := 0; i < silence; i++ {
			g.observe(voiceFixture(0), "listening")
		}
		for i := 0; i < 20; i++ {
			if g.observe(voiceFixture(18), "listening").end {
				t.Fatalf("cut speech after a %d ms pause, resumed frame %d", silence*10, i)
			}
		}
		for i := 1; i <= 70; i++ {
			if got := g.observe(voiceFixture(0), "listening").end; got != (i == 70) {
				t.Fatalf("bad endpoint after resumed word at %d ms", i*10)
			}
		}
	}
}

func TestMicrophoneFollowUpRejectsScatteredClicks(t *testing.T) {
	var frames [][]byte
	for i := 0; i < 20; i++ {
		frame := keyboardTransientFixture(40)
		if i%4 == 0 {
			frame = voiceFixture(0)
		}
		frames = append(frames, frame)
	}
	if newNativeActivityGate().preRollHasVoice(frames, 6) {
		t.Fatal("scattered clicks counted as sustained follow-up speech")
	}
}

func TestMicrophoneCloseDiscardsQueuedSpeech(t *testing.T) {
	w := &persistentCaptureWorker{running: true, subscribers: make(map[uint64]chan captureFrame)}
	sub, err := w.subscribe(0)
	if err != nil {
		t.Fatal(err)
	}
	sub.frames <- captureFrame{data: voiceFixture(30)}
	sub.close()
	for i := 0; i < 32; i++ {
		if _, _, err := sub.read(); !errors.Is(err, io.EOF) {
			t.Fatal("read returned buffered microphone audio after close")
		}
	}
}

func TestMicrophoneShutdownReleasesBlockedSubscribers(t *testing.T) {
	old := globalCaptureWorker
	t.Cleanup(func() { globalCaptureWorker = old })
	w := &persistentCaptureWorker{running: true, subscribers: make(map[uint64]chan captureFrame),
		stopChan: make(chan struct{}), stoppedChan: make(chan struct{})}
	globalCaptureWorker = w
	close(w.stoppedChan)
	sub, err := w.subscribe(0)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.close()
	done := make(chan error, 1)
	go func() { _, _, err := sub.read(); done <- err }()
	stopPersistentCapture()
	select {
	case err := <-done:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("expected EOF, got %v", err)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("subscriber blocked after shutdown")
	}
}

func TestMicrophoneFollowUpPrefixPreservesOnsetAfterGuard(t *testing.T) {
	const guard = 1000000
	for _, count := range []int{3, 6, 10} {
		var prefix followUpPrefix
		g := newNativeActivityGate()
		g.followup = true
		g.lastPhase = "speaking"
		for i := -20; i < count; i++ {
			prefix.push(voiceFixture(12), guard+int64(i)*10000, guard)
		}
		frames := prefix.take(guard+int64(count)*10000, guard)
		if len(frames) != count || len(prefix.frames) != 0 {
			t.Fatalf("guard leaked or onset lost: %d frames, want %d", len(frames), count)
		}
		started := g.resumeFollowUp(frames)
		if started != (count >= 6) {
			t.Fatalf("wrong start for %d buffered frames", count)
		}
		for i := count; i < 6; i++ {
			if g.observe(voiceFixture(12), "listening").start != (i == 5) {
				t.Fatal("onset split across arm boundary")
			}
		}
		if !g.active {
			t.Fatal("quiet follow-up was dropped")
		}
		if newNativeActivityGate().resumeFollowUp(frames) {
			t.Fatal("follow-up sensitivity leaked into a fresh wake")
		}
	}
}

func TestMicrophoneFollowUpDiscardsStaleOrGuardedAudio(t *testing.T) {
	for _, test := range []struct{ now, guard int64 }{{1300000, 1000000}, {1110000, 1100000}} {
		var prefix followUpPrefix
		for i := int64(0); i < 10; i++ {
			prefix.push(voiceFixture(40), 1000000+i*10000, 1000000)
		}
		if len(prefix.take(test.now, test.guard)) != 0 {
			t.Fatal("stale follow-up survived a gap or guard extension")
		}
	}
}

func TestMicrophoneReconnectDoesNotJoinWords(t *testing.T) {
	g := newNativeActivityGate()
	for i := int64(0); i < 6; i++ {
		g.captureGap(1000000 + i*10000)
		g.observe(voiceFixture(20), "listening")
	}
	if g.captureGap(1150000) || g.consecutive != 0 {
		t.Fatal("short gap should reset onset without closing the turn")
	}
	for i := int64(0); i < 20; i++ {
		g.captureGap(1160000 + i*10000)
		g.observe(voiceFixture(20), "listening")
	}
	if !g.captureGap(3000000) || !g.observe(voiceFixture(20), "capture-gap").end || g.active {
		t.Fatal("reconnect did not close the previous activity")
	}
}

func TestMicrophoneHealthCountsGapsAndSlowSubscribers(t *testing.T) {
	old := globalCaptureWorker
	t.Cleanup(func() { globalCaptureWorker = old })
	w := &persistentCaptureWorker{running: true, ring: NewAudioRingBuffer(2),
		subscribers: map[uint64]chan captureFrame{1: make(chan captureFrame, 1), 2: make(chan captureFrame, 3)}}
	globalCaptureWorker = w
	now := monotonicMicros()
	for _, ts := range []int64{now - 100000, now - 90000, now} {
		w.publish(voiceFixture(10), ts)
	}
	h := captureHealth()
	if h["running"] != true || h["frames_read"] != uint64(3) || h["frame_gaps"] != uint64(1) ||
		h["subscriber_drops"] != uint64(2) || len(w.subscribers[2]) != 3 || h["buffered_frames"] != 2 {
		t.Fatalf("bad stream health: %v", h)
	}
	w.running = false
	w.publish(voiceFixture(20), now+10000)
	if captureHealth()["running"] == true || w.framesRead != 3 {
		t.Fatal("late frame revived a stopped microphone")
	}
}

func TestMicrophoneDelayedWakeRetainsFullPrefix(t *testing.T) {
	old := globalCaptureWorker
	t.Cleanup(func() { globalCaptureWorker = old })
	w := &persistentCaptureWorker{running: true, ring: NewAudioRingBuffer(400), subscribers: make(map[uint64]chan captureFrame)}
	globalCaptureWorker = w
	now := monotonicMicros()
	for i := int64(400); i > 0; i-- {
		w.publish(voiceFixture(10), now-i*10000)
	}
	sub, err := openBufferedNativeCapture(micWake{wakeHotword, now - 1200000})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.close()
	_, first, err := sub.read()
	if err != nil || first > sub.uploadAfterUs {
		t.Fatalf("lost %d us of requested audio during delayed wake: %v", first-sub.uploadAfterUs, err)
	}
}

func TestMicrophoneQuietSpeechAfterLoudPreWakeNoise(t *testing.T) {
	g := newNativeActivityGate()
	for i := 0; i < 50; i++ {
		g.warm(noiseFixture(180))
	}
	g.allowStart = false
	for i := 0; i < 200; i++ {
		g.observe(voiceFixture(0), "listening")
	}
	g.markWakeBoundary()
	for i := 0; i < 25; i++ {
		g.observeDuckedBackground(voiceFixture(0))
		g.observe(voiceFixture(0), "listening")
	}
	for i := 0; i < 20; i++ {
		if g.observe(voiceFixture(12), "listening").start {
			return
		}
	}
	t.Fatalf("quiet speech lost after noise stopped: floor=%.1f threshold=%.1f", g.noiseFloor, g.threshold)
}

func TestMicrophoneWakeCueThresholdIsBounded(t *testing.T) {
	g := newNativeActivityGate()
	for i := 0; i < 50; i++ {
		g.warm(noiseFixture(180))
	}
	g.observe(voiceFixture(0), "listening")
	g.markWakeBoundary()
	g.quickWakeUntil = g.frames + 80
	voice := voiceFixture(40)
	for i := 0; i < len(voice)/2; i++ {
		sample := int16(binary.LittleEndian.Uint16(voice[i*2:]))
		harmonic := int16(42 * math.Sin(2*math.Pi*1000*float64(i)/16000))
		binary.LittleEndian.PutUint16(voice[i*2:], uint16(sample+harmonic))
	}
	for i := 0; i < 10; i++ {
		if g.observeWithWakeCue(voice, "listening", true).start {
			return
		}
	}
	t.Fatalf("wake threshold exceeded live ceiling after loud history: floor=%.1f", g.noiseFloor)
}

func TestMicrophoneMuteDiscardsBacklogAndDelayedAudio(t *testing.T) {
	old := globalCaptureWorker
	t.Cleanup(func() { globalCaptureWorker = old })
	w := &persistentCaptureWorker{running: true, ring: NewAudioRingBuffer(400), subscribers: make(map[uint64]chan captureFrame)}
	globalCaptureWorker = w
	sub, err := w.subscribe(0)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.close()
	w.publish(voiceFixture(10), monotonicMicros()-30000)
	w.setMuted(true)
	w.publish(voiceFixture(20), monotonicMicros()-20000)
	if h := captureHealth(); h["running"] != true || h["muted"] != true || h["buffered_frames"] != 0 {
		t.Fatalf("bad health during mute: %v", h)
	}
	if _, err := w.subscribe(0); err == nil {
		t.Fatal("opened microphone while muted")
	}
	w.setMuted(false)
	w.publish(voiceFixture(30), w.resumeUs-10000)
	w.publish(voiceFixture(40), w.resumeUs+10000)
	if _, _, err := sub.read(); !errors.Is(err, io.EOF) {
		t.Fatal("old subscription returned audio after mute")
	}
	if frames := w.ring.GetPreRoll(10); len(frames) != 1 || !bytes.Equal(frames[0], voiceFixture(40)) {
		t.Fatal("pre-mute or delayed muted audio leaked into new wake")
	}
}

func TestMicrophoneRepeatWakeBuffersDuringCleanupAndHonoursStop(t *testing.T) {
	old := globalCaptureWorker
	t.Cleanup(func() { globalCaptureWorker = old })
	w := &persistentCaptureWorker{running: true, ring: NewAudioRingBuffer(400), subscribers: make(map[uint64]chan captureFrame)}
	globalCaptureWorker = w
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := controller{state: "connecting", connectingCancel: cancel}
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.startAfterNativeWake(nil, micWake{wakeHotword, monotonicMicros()})
	}()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("old connection not cancelled")
	}
	w.publish(voiceFixture(40), monotonicMicros())
	w.mu.Lock()
	buffered := len(w.subscribers[1])
	w.mu.Unlock()
	c.stop()
	c.mu.Lock()
	c.connectingCancel = nil
	c.state = "idle"
	c.mu.Unlock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("pending wake did not finish")
	}
	if buffered != 1 || len(w.subscribers) != 0 || c.busy() {
		t.Fatalf("buffered=%d subscriptions=%d busy=%v", buffered, len(w.subscribers), c.busy())
	}
}

func TestMicrophoneWakeSourceKeepsSeparateHistory(t *testing.T) {
	for source, want := range map[wakeSource]int64{wakeHotword: 2500000, wakeDJ: 3000000, wakeManual: 0, wakeTouch: 300000} {
		if got := (micWake{source: source}).prefixUs(); got != want {
			t.Fatalf("source %d: prefix %d, want %d", source, got, want)
		}
	}
}

func TestMicrophoneDuckingDoesNotLearnQuietVoiceAsNoise(t *testing.T) {
	g := newNativeActivityGate()
	g.threshold = 20
	g.noiseFloor = 15
	for i := 0; i < 30; i++ {
		g.observeDuckedBackground(voiceFixture(9))
	}
	if g.duckedCount != 0 || g.threshold != 20 {
		t.Fatal("learned voice as the new room level")
	}
}

func TestMicrophoneDuplicateHardwareWakeDoesNotInterruptSetup(t *testing.T) {
	for _, order := range [][2]int64{{1000000, 1200000}, {1200000, 1000000}} {
		c := controller{}
		if !c.acceptWakeLocked(micWake{wakeHotword, order[0]}, false) ||
			c.acceptWakeLocked(micWake{wakeHotword, order[1]}, true) {
			t.Fatalf("duplicate hardware wake accepted: %v", order)
		}
		if !c.acceptWakeLocked(micWake{wakeHotword, 3000000}, true) {
			t.Fatal("later real wake was suppressed")
		}
	}
}

func TestMicrophoneStopWordsInsideRequests(t *testing.T) {
	for _, phrase := range []string{
		"Скажи слово стоп", "Сколько денег хватит на неделю?",
		"Включи песню Тишина", "Что значит пауза в музыке?", "Не выключи музыку случайно",
		"Повтори фразу не надо", "Переведи на английский слово отбой",
	} {
		if isStopCommand(phrase) || conversationDone(phrase) {
			t.Errorf("discarded actual request %q", phrase)
		}
	}
	for _, phrase := range []string{"Эй, Google, замолчи, пожалуйста", "Ну хватит", "Всё, стоп!", "Hey Google, stop talking", "Стоп музыку", "Окей Гугл, хватит"} {
		if !isStopCommand(phrase) && !conversationDone(phrase) {
			t.Errorf("missed stop %q", phrase)
		}
	}
}

func TestMicrophonePolitePauseIsNotAssistantStop(t *testing.T) {
	for _, phrase := range []string{"Окей, Гугл, пауза, пожалуйста", "Please pause the music", "stop the music please", "поставь на паузу"} {
		if !isMediaPauseCommand(phrase) {
			t.Errorf("not a media pause: %q", phrase)
		}
	}
	if isMediaPauseCommand("stop talking") || isMediaPauseCommand("замолчи") {
		t.Fatal("assistant stop would pause Spotify")
	}
}

func TestMicrophoneEmptyTurnKeepsDelayedCommand(t *testing.T) {
	g := newNativeActivityGate()
	g.allowStart = false
	var p followUpPrefix
	for i := 0; i < 250; i++ {
		level := 0
		if i >= 145 && i < 174 {
			level = 16
		}
		frame := voiceFixture(level)
		if g.observe(frame, "awaiting-transcript").start {
			t.Fatal("sent new input before empty response")
		}
		p.pushBounded(frame, int64(i+1)*10000, 0, 200)
	}
	g.allowStart = true
	frames := p.take(2510000, 0)
	if len(frames) != 200 || !g.resumeAfterEmptyTurn(frames) {
		t.Fatal("lost speech while waiting for empty response")
	}
	if !bytes.Equal(frames[95], voiceFixture(16)) || len(p.frames) != 0 {
		t.Fatal("lost or duplicated onset")
	}
	if !g.observe(voiceFixture(0), "listening").audio {
		t.Fatal("recovered turn was not open for live capture")
	}
}

func TestMicrophoneEmptyTurnDoesNotForceNoiseOrDisarmedInput(t *testing.T) {
	g := newNativeActivityGate()
	var frames [][]byte
	for i := 0; i < 200; i++ {
		frame := noiseFixture(30)
		if i%20 < 4 {
			frame = keyboardTransientFixture(50)
		}
		frames = append(frames, frame)
	}
	if g.resumeAfterEmptyTurn(frames) {
		t.Fatal("noise triggered replay")
	}
	g.allowStart = false
	for i := range frames {
		frames[i] = voiceFixture(50)
	}
	if g.resumeAfterEmptyTurn(frames) {
		t.Fatal("replayed speech after disarm")
	}
}

func TestMicrophoneLocalControlsWaitForCompletePhrase(t *testing.T) {
	for _, parts := range [][2]string{{"Останови", " таймер"}, {"Включи песню", " Тишина"}, {"Следующий", " вопрос"}, {"Спасибо", " за помощь, сколько времени?"}} {
		for _, active := range []bool{false, true} {
			if localControlReady(M{"inputTranscription": M{"text": parts[0]}}, active) {
				t.Fatalf("premature local command %q", parts[0])
			}
		}
		full := parts[0] + parts[1]
		if quickMediaAction(full) != "" || isStopCommand(full) || conversationDone(full) {
			t.Fatalf("lost full request %q", full)
		}
	}
	for _, event := range []M{{"inputTranscription": M{"finished": true}}, {"turnComplete": true}, {"modelTurn": M{}}} {
		if !localControlReady(event, false) || localControlReady(event, true) {
			t.Fatalf("wrong control boundary: %v", event)
		}
	}
}

func TestMicrophoneUnconfirmedToolCannotBlockRetry(t *testing.T) {
	if waitForToolReply(false, false, false, true) {
		t.Fatal("unconfirmed tool swallowed an empty turn")
	}
	if !waitForToolReply(false, false, true, true) || !waitForToolReply(true, false, true, false) {
		t.Fatal("lost an authorized tool response")
	}
	if waitForToolReply(true, true, true, false) {
		t.Fatal("Spotify announcement cannot complete")
	}
}

func TestMicrophoneEchoRevokesPartialTranscript(t *testing.T) {
	var guard wakeRequestGuard
	if !guard.acceptTranscript("Включаю") || !isLikelyAssistantEcho("Включаю музыку", "Включаю музыку в Spotify") {
		t.Fatal("fixture no longer simulates streamed echo")
	}
	guard.rejectEcho()
	if guard.allowResponse() || guard.queueAudio(voiceFixture(30)) != nil {
		t.Fatal("echo allowed playback")
	}
	guard.rejectEcho()
	if !guard.acceptTranscript("Какая погода завтра?") || len(guard.takeAudio()) != 0 {
		t.Fatal("stale echo playback reached the real request")
	}
}

func TestMicrophoneSlowConsumerKeepsNewestAudio(t *testing.T) {
	slow, live := make(chan captureFrame, 2), make(chan captureFrame, 4)
	w := &persistentCaptureWorker{running: true, ring: NewAudioRingBuffer(4), subscribers: map[uint64]chan captureFrame{1: slow, 2: live}}
	for i := int64(1); i <= 4; i++ {
		w.publish(voiceFixture(20), i*10000)
	}
	if w.droppedFrames != 2 || len(live) != 4 || len(slow) != 2 || (<-slow).timestamp != 30000 || (<-slow).timestamp != 40000 {
		t.Fatal("stalled reader retained stale audio instead of the newest two frames")
	}
}

func TestMicrophoneNoDuplicateOrReplayedAudio(t *testing.T) {
	sub := make(chan captureFrame, 8)
	w := &persistentCaptureWorker{running: true, ring: NewAudioRingBuffer(8), subscribers: map[uint64]chan captureFrame{1: sub}}
	for _, ts := range []int64{1000000, 1010000, 1010000, 1000000, math.MaxInt64, 1020000} {
		w.publish(voiceFixture(20), ts)
	}
	if len(sub) != 3 || w.ring.count != 3 || w.lastFrameUs != 1020000 {
		t.Fatal("duplicate or backwards capture data entered live audio and history")
	}
	w.publish(voiceFixture(20), 2020000)
	if w.repeatedFrames != 1 || w.reversedFrames != 1 || w.futureFrames != 1 || w.forwardGaps != 1 || w.frameGaps != 4 || w.maxFrameDeltaUs != 1000000 {
		t.Fatal("capture diagnostics conflated duplicate, reversed, future and missing frames")
	}
	if w.ring.count != 1 {
		t.Fatal("old utterance survived a full endpoint gap")
	}
}

func TestMicrophoneWakeOnsetCannotStraddleMissingAudio(t *testing.T) {
	g := newNativeActivityGate()
	var frames [][]byte
	for i := int64(0); i < 8; i++ {
		ts := 1000000 + i*10000
		if i >= 4 {
			ts += 120000
		}
		g.captureGap(ts)
		frames = append(frames, voiceFixture(30))
	}
	g.captureGap(1200000)
	if g.wakePreRollHasVoice(frames, 8) {
		t.Fatal("two 40ms bursts separated by a dropout opened a wake turn")
	}
	for i := int64(1); i <= 8; i++ {
		g.captureGap(1200000 + i*10000)
		frames = append(frames, voiceFixture(30))
	}
	if !g.wakePreRollHasVoice(frames, 8) {
		t.Fatal("continuous speech after dropout was lost")
	}
}

func TestMicrophoneRawGainLimitsBothEndsOfRamp(t *testing.T) {
	pcm := make([]byte, 320)
	binary.LittleEndian.PutUint16(pcm, 0x8000)
	binary.LittleEndian.PutUint16(pcm[318:], 0x7fff)
	start, end := limitedMicGain(16, 6, 32768)
	peak, clipped := gainPCM16Ramp(pcm, start, end)
	if clipped != 0 || peak != 23170 {
		t.Fatalf("transient peak=%d clipped=%d", peak, clipped)
	}
	start, end = limitedMicGain(end, 6, 300)
	if start >= 1 || end != 6 {
		t.Fatal("quiet audio did not ramp back to configured gain")
	}
}

func TestMicrophoneDistinctFollowUpIsNotEcho(t *testing.T) {
	for _, pair := range [][2]string{
		{"Нет, не включай музыку", "Включай музыку или нет?"},
		{"На 15 минут", "На 10 минут?"},
		{"Да, да", "Скажите да или нет"},
		{"А завтра в Москве?", "Сегодня в Москве дождь, завтра в Омске снег."},
		{"Play jazz", "Jazz is ready. Should I play it?"},
		{"Не надо", "Надо или не надо смотреть?"},
	} {
		if isLikelyAssistantEcho(pair[0], pair[1]) {
			t.Errorf("suppressed %q after %q", pair[0], pair[1])
		}
	}
}

func TestMicrophoneEchoKeepsWordOrderAndNormalizesWake(t *testing.T) {
	for _, pair := range [][2]string{
		{"Слушаю вас", "Я слушаю вас."},
		{"Окей, Гугл, все еще слушаю", "Всё ещё слушаю."},
		{"Я могу помочь вам завтра", "Я могу ещё помочь вам завтра."},
	} {
		if !isLikelyAssistantEcho(pair[0], pair[1]) {
			t.Errorf("missed echo %q", pair[0])
		}
	}
}

func TestMicrophoneRequestBeforeThanks(t *testing.T) {
	for _, phrase := range []string{"Сколько времени? Спасибо!", "Какая погода завтра? Спасибо.", "Set a timer. Thank you."} {
		if conversationDone(phrase) {
			t.Errorf("discarded request %q", phrase)
		}
	}
	for _, phrase := range []string{"Нет. Спасибо.", "Всё! Спасибо!", "Thanks. No more help."} {
		if !conversationDone(phrase) {
			t.Errorf("missed goodbye %q", phrase)
		}
	}
}

func TestMicrophoneCompletedArtifactRevokesPartialWord(t *testing.T) {
	var g wakeRequestGuard
	if !g.acceptTranscript("Слу") {
		t.Fatal("expected a plausible partial word")
	}
	if g.acceptTranscript("Слушаю") || g.allowResponse() {
		t.Fatal("assistant cue kept authorization from a partial word")
	}
	if !g.acceptTranscript("Слушаю новости, какая погода?") {
		t.Fatal("lost subsequent real request")
	}
}
