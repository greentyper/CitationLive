package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"os"
	"os/exec"
	"sync"
	"time"
)

type nativeCapture struct {
	cmd              *exec.Cmd
	output           io.ReadCloser
	frames           chan captureFrame
	bufferStop       chan struct{}
	workerStop       <-chan struct{}
	stopOnce         sync.Once
	subID            uint64
	isSub            bool
	worker           *persistentCaptureWorker
	uploadAfterUs    int64
	wakeBoundaryUs   int64
	serviceConn      net.Conn
	servicePending   []byte
	serviceTimestamp int64
}

type captureFrame struct {
	data      []byte
	timestamp int64
	err       error
}

// AudioRingBuffer holds 2.0s of recent 16 kHz S16_LE PCM audio frames (200 chunks of 10ms / 320 bytes).
type AudioRingBuffer struct {
	mu       sync.RWMutex
	capacity int
	chunks   [][]byte
	frames   []captureFrame
	head     int
	count    int
	Count    int
}

// NewAudioRingBuffer constructs an AudioRingBuffer with the specified capacity.
func NewAudioRingBuffer(capacity int) *AudioRingBuffer {
	if capacity <= 0 {
		capacity = 200 // 2.0s at 10ms per chunk (16 kHz mono S16_LE = 320 bytes)
	}
	return &AudioRingBuffer{
		capacity: capacity,
		chunks:   make([][]byte, capacity),
		frames:   make([]captureFrame, capacity),
	}
}

// WriteChunk appends a PCM chunk into the circular ring buffer.
func (r *AudioRingBuffer) WriteChunk(pcm []byte) {
	if len(pcm) == 0 {
		return
	}
	r.WriteFrame(pcm, monotonicMicros())
}

// WriteFrame appends a PCM chunk with associated monotonic microsecond timestamp.
func (r *AudioRingBuffer) WriteFrame(pcm []byte, timestamp int64) {
	if len(pcm) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	c := make([]byte, len(pcm))
	copy(c, pcm)
	r.chunks[r.head] = c
	r.frames[r.head] = captureFrame{data: c, timestamp: timestamp}
	r.head = (r.head + 1) % r.capacity
	if r.count < r.capacity {
		r.count++
		r.Count = r.count
	}
}

// FlushPreWake clears any historical audio collected prior to the wake-word trigger,
// ensuring zero frames preceding "Hey Google" are retained or sent.
func (r *AudioRingBuffer) FlushPreWake() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.head = 0
	r.count = 0
	r.Count = 0
	for i := range r.chunks {
		r.chunks[i] = nil
	}
	for i := range r.frames {
		r.frames[i] = captureFrame{}
	}
}

// GetPreRoll extracts the specified duration or count of historical chunks in chronological order.
func (r *AudioRingBuffer) GetPreRoll(args ...any) [][]byte {
	r.mu.RLock()
	defer r.mu.RUnlock()
	numChunks := 100 // default 1.0s = 100 chunks of 10ms
	if len(args) > 0 {
		switch v := args[0].(type) {
		case int:
			numChunks = v
		case time.Duration:
			numChunks = int(v / (10 * time.Millisecond))
		}
	}
	if numChunks <= 0 || r.count == 0 {
		return nil
	}
	if numChunks > r.count {
		numChunks = r.count
	}
	if numChunks > r.capacity {
		numChunks = r.capacity
	}
	res := make([][]byte, numChunks)
	start := (r.head - numChunks + r.capacity) % r.capacity
	for i := 0; i < numChunks; i++ {
		idx := (start + i) % r.capacity
		res[i] = make([]byte, len(r.chunks[idx]))
		copy(res[i], r.chunks[idx])
	}
	return res
}

// GetPreRollDuration retrieves the pre-roll window matching the specified duration.
func (r *AudioRingBuffer) GetPreRollDuration(duration time.Duration) [][]byte {
	return r.GetPreRoll(duration)
}

// GetPreRollFrames retrieves historical captureFrame instances preserving monotonic timestamps.
func (r *AudioRingBuffer) GetPreRollFrames(args ...any) []captureFrame {
	r.mu.RLock()
	defer r.mu.RUnlock()
	numFrames := 100 // default 1.0s
	if len(args) > 0 {
		switch v := args[0].(type) {
		case int:
			numFrames = v
		case time.Duration:
			numFrames = int(v / (10 * time.Millisecond))
		}
	}
	if numFrames <= 0 || r.count == 0 {
		return nil
	}
	if numFrames > r.count {
		numFrames = r.count
	}
	if numFrames > r.capacity {
		numFrames = r.capacity
	}
	res := make([]captureFrame, numFrames)
	start := (r.head - numFrames + r.capacity) % r.capacity
	for i := 0; i < numFrames; i++ {
		idx := (start + i) % r.capacity
		dataCopy := make([]byte, len(r.frames[idx].data))
		copy(dataCopy, r.frames[idx].data)
		res[i] = captureFrame{
			data:      dataCopy,
			timestamp: r.frames[idx].timestamp,
		}
	}
	return res
}

type persistentCaptureWorker struct {
	mu              sync.Mutex
	muted           bool
	resumeUs        int64
	subscriberStop  chan struct{}
	ring            *AudioRingBuffer
	subscribers     map[uint64]chan captureFrame
	nextSubID       uint64
	framesRead      uint64
	readErrors      uint64
	droppedFrames   uint64
	frameGaps       uint64
	repeatedFrames  uint64
	reversedFrames  uint64
	futureFrames    uint64
	forwardGaps     uint64
	maxFrameDeltaUs int64
	lastFrameUs     int64
	source          *nativeCapture
	running         bool
	connected       bool
	stopChan        chan struct{}
	stoppedChan     chan struct{}
}

var globalCaptureWorker = &persistentCaptureWorker{
	ring:        NewAudioRingBuffer(400),
	subscribers: make(map[uint64]chan captureFrame),
}

// Keep the service health probe live during mute, but discard all audio.
// Flush both transitions so late frames from the muted interval cannot be
// included in the next wake's pre-roll.
func (w *persistentCaptureWorker) setMuted(muted bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.muted != muted {
		w.muted = muted
		if muted {
			w.closeSubscribersLocked()
		} else {
			w.resumeUs = monotonicMicros()
		}
		if w.ring != nil {
			w.ring.FlushPreWake()
		}
	}
}

func (w *persistentCaptureWorker) isRunning() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.running
}

func (w *persistentCaptureWorker) subscribe(preRollChunks int) (*nativeCapture, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.subscribeLocked(preRollChunks)
}

func (w *persistentCaptureWorker) subscribeAtWakeBoundary() (*nativeCapture, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ring != nil {
		w.ring.FlushPreWake()
	}
	return w.subscribeLocked(0)
}

func (w *persistentCaptureWorker) closeSubscribersLocked() {
	if w.subscriberStop != nil {
		close(w.subscriberStop)
		w.subscriberStop = nil
	}
	clear(w.subscribers)
}

func (w *persistentCaptureWorker) subscribeLocked(preRollChunks int) (*nativeCapture, error) {
	if !w.running {
		return nil, io.EOF
	}
	if w.muted {
		return nil, errors.New("microphone muted")
	}
	if w.subscriberStop == nil {
		w.subscriberStop = make(chan struct{})
	}
	frames := make(chan captureFrame, 1600)
	if preRollChunks > 0 {
		for _, frame := range w.ring.GetPreRollFrames(min(preRollChunks, cap(frames))) {
			frames <- frame
		}
	}
	w.nextSubID++
	w.subscribers[w.nextSubID] = frames
	return &nativeCapture{
		frames: frames, bufferStop: make(chan struct{}), workerStop: w.subscriberStop,
		subID: w.nextSubID, isSub: true, worker: w,
	}, nil
}

func (w *persistentCaptureWorker) unsubscribe(subID uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.subscribers, subID)
}

// startPersistentCapture initiates continuous background capture without process respawning.
func startPersistentCapture() error {
	w := globalCaptureWorker
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.running {
		return nil
	}
	if w.stoppedChan != nil {
		select {
		case <-w.stoppedChan:
		default:
			return errors.New("microphone worker is stopping")
		}
	}
	w.running = true
	w.stopChan = make(chan struct{})
	w.stoppedChan = make(chan struct{})
	go w.run(w.stopChan, w.stoppedChan)
	return nil
}

// stopPersistentCapture cleanly stops the continuous background worker.
func stopPersistentCapture() {
	globalCaptureWorker.mu.Lock()
	if !globalCaptureWorker.running {
		globalCaptureWorker.mu.Unlock()
		return
	}
	globalCaptureWorker.running = false
	globalCaptureWorker.connected = false
	close(globalCaptureWorker.stopChan)
	globalCaptureWorker.closeSubscribersLocked()
	stopped := globalCaptureWorker.stoppedChan
	source := globalCaptureWorker.source
	globalCaptureWorker.mu.Unlock()

	if source != nil {
		source.close()
	}
	select {
	case <-stopped:
	case <-time.After(1 * time.Second):
	}
}

// Keep the ring snapshot and live delivery under the same lock.
func (w *persistentCaptureWorker) publish(data []byte, ts int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.running {
		return
	}
	w.framesRead++
	// Capture timestamps use the device monotonic clock across reconnects.
	// Replayed packets must not refresh health or reach a new wake.
	if ts <= w.lastFrameUs || ts > monotonicMicros()+100000 {
		switch {
		case ts == w.lastFrameUs:
			w.repeatedFrames++
		case ts < w.lastFrameUs:
			w.reversedFrames++
		default:
			w.futureFrames++
		}
		w.frameGaps++
		return
	}
	if w.lastFrameUs > 0 && ts-w.lastFrameUs > captureContinuityUs {
		w.frameGaps++
		w.forwardGaps++
		w.maxFrameDeltaUs = max(w.maxFrameDeltaUs, ts-w.lastFrameUs)
		if ts-w.lastFrameUs >= captureEndpointUs {
			w.ring.FlushPreWake()
		}
	}
	w.lastFrameUs = ts
	w.connected = true
	if w.muted || ts < w.resumeUs {
		return
	}
	w.ring.WriteFrame(data, ts)
	frame := captureFrame{data: data, timestamp: ts}
	for _, sub := range w.subscribers {
		select {
		case sub <- frame:
			continue
		default:
		}
		// Prefer recent speech. A concurrent reader may have freed space
		// already. Only this worker writes to a subscribed queue.
		if len(sub) == cap(sub) {
			select {
			case <-sub:
				w.droppedFrames++
			default:
			}
		}
		select {
		case sub <- frame:
		default:
			w.droppedFrames++
		}
	}
}

func (w *persistentCaptureWorker) run(stop <-chan struct{}, stopped chan<- struct{}) {
	defer close(stopped)
	for {
		select {
		case <-stop:
			return
		default:
		}

		c, err := openNativeCapture()
		if err != nil {
			log.Println("persistent capture spawn error:", clean(err))
			select {
			case <-stop:
				return
			case <-time.After(500 * time.Millisecond):
				continue
			}
		}

		w.mu.Lock()
		if !w.running {
			w.mu.Unlock()
			c.close()
			return
		}
		w.source = c
		w.mu.Unlock()

	capture:
		for {
			select {
			case <-stop:
				break capture
			default:
			}
			data, ts, err := c.readDirect()
			if err != nil {
				if w.isRunning() {
					log.Println("persistent capture read error, restarting:", clean(err))
				}
				break
			}
			w.publish(data, ts)
		}
		w.mu.Lock()
		w.source = nil
		if w.running {
			w.readErrors++
		}
		w.connected = false
		w.ring.FlushPreWake()
		w.mu.Unlock()
		c.close()
		select {
		case <-stop:
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// openSessionAtWakeBoundary returns a channel that streams audio strictly from the wake-word boundary,
// flushing any pre-wake audio so zero frames preceding the wake word are sent, and streaming incoming frames
// from globalCaptureWorker until context cancellation or session close.
func openSessionAtWakeBoundary(ctx ...context.Context) (chan []byte, error) {
	sub, err := globalCaptureWorker.subscribeAtWakeBoundary()
	if err != nil {
		return nil, err
	}
	ch := make(chan []byte, 1600)
	go func() {
		defer close(ch)
		defer sub.close()

		var cancelChan <-chan struct{}
		if len(ctx) > 0 && ctx[0] != nil {
			cancelChan = ctx[0].Done()
			go func() {
				select {
				case <-cancelChan:
					sub.close()
				case <-sub.bufferStop:
				}
			}()
		}

		for {
			data, _, err := sub.read()
			if err != nil {
				return
			}

			select {
			case ch <- data:
			case <-cancelChan:
				return
			case <-sub.bufferStop:
				return
			case <-sub.workerStop:
				return
			}
		}
	}()
	return ch, nil
}

// openSessionWithPreRoll pre-populates a channel with pre-roll audio frames ahead of real-time streaming.
func openSessionWithPreRoll(ring *AudioRingBuffer) (chan []byte, error) {
	if ring == nil {
		ring = globalCaptureWorker.ring
	}
	ch := make(chan []byte, 1600)
	preRoll := ring.GetPreRoll(100)
	for _, chunk := range preRoll {
		ch <- chunk
	}
	return ch, nil
}

type wakeSource int

const (
	wakeManual wakeSource = iota
	wakeTouch
	wakeHotword
	wakeDJ
)

type micWake struct {
	source wakeSource
	atUs   int64
}

func (wake micWake) prefixUs() int64 {
	switch wake.source {
	case wakeHotword:
		return 2500000
	case wakeDJ:
		return 3000000
	case wakeTouch:
		return 300000
	default:
		return 0
	}
}

func openBufferedNativeCapture(wake micWake) (*nativeCapture, error) {
	if globalCaptureWorker.isRunning() {
		now := monotonicMicros()
		if wake.atUs == 0 {
			wake.atUs = now
		}
		// Include delivery latency in the snapshot. The ring bounds the
		// history to four seconds; uploadAfterUs still limits what is sent.
		after := wake.atUs - wake.prefixUs()
		chunks := max(300, min(400, int((now-after+9999)/10000)))
		capture, err := globalCaptureWorker.subscribe(chunks)
		if capture != nil {
			capture.wakeBoundaryUs = wake.atUs
			capture.uploadAfterUs = after
		}
		return capture, err
	}
	c, e := openNativeCapture()
	if e != nil {
		return nil, e
	}
	c.frames = make(chan captureFrame, 1600)
	c.bufferStop = make(chan struct{})
	go func() {
		defer close(c.frames)
		for {
			data, timestamp, e := c.readDirect()
			select {
			case c.frames <- captureFrame{data, timestamp, e}:
			case <-c.bufferStop:
				return
			}
			if e != nil {
				return
			}
		}
	}()
	return c, nil
}

func openNativeCapture() (*nativeCapture, error) {
	if usingNativeCaptureService() {
		return openCaptureService()
	}
	c := exec.Command("/data/opt/citation-gemini/citation-capture")
	c.Stderr = io.Discard
	c.Env = append(os.Environ(), "ALSA_CONFIG=/etc/asound-product.conf")
	out, e := c.StdoutPipe()
	if e != nil {
		return nil, e
	}
	if e = c.Start(); e != nil {
		return nil, e
	}
	return &nativeCapture{cmd: c, output: out}, nil
}

func (c *nativeCapture) read() ([]byte, int64, error) {
	if c.frames != nil {
		select {
		case <-c.bufferStop:
			return nil, 0, io.EOF
		case <-c.workerStop:
			return nil, 0, io.EOF
		case f, ok := <-c.frames:
			// A buffered frame and cancellation can both be ready. Never
			// pass queued speech to the uploader once the mic has closed.
			select {
			case <-c.bufferStop:
				return nil, 0, io.EOF
			case <-c.workerStop:
				return nil, 0, io.EOF
			default:
			}
			if !ok {
				return nil, 0, io.EOF
			}
			return f.data, f.timestamp, f.err
		}
	}
	return c.readDirect()
}

func (c *nativeCapture) readDirect() ([]byte, int64, error) {
	if c.serviceConn != nil {
		return c.readService()
	}
	var h [16]byte
	if _, e := io.ReadFull(c.output, h[:]); e != nil {
		return nil, 0, e
	}
	if string(h[:4]) != "CAP0" || binary.LittleEndian.Uint32(h[12:]) != 160 {
		return nil, 0, errors.New("invalid capture header")
	}
	data := make([]byte, 320)
	_, e := io.ReadFull(c.output, data)
	return data, int64(binary.LittleEndian.Uint64(h[4:12])), e
}

func (c *nativeCapture) close() {
	c.stopOnce.Do(func() {
		if c.bufferStop != nil {
			close(c.bufferStop)
		}
		if c.isSub {
			if c.worker != nil {
				c.worker.unsubscribe(c.subID)
			} else {
				globalCaptureWorker.unsubscribe(c.subID)
			}
			return
		}
		if c.serviceConn != nil {
			c.serviceConn.Close()
		}
		if c.output != nil {
			c.output.Close()
		}
		if c.cmd != nil && c.cmd.Process != nil {
			c.cmd.Process.Kill()
			c.cmd.Wait()
		}
	})
}
func echoProbe(path string) error {
	processor, e := openAecPipeline()
	if e != nil {
		return e
	}
	defer processor.close()
	capture, e := openNativeCapture()
	if e != nil {
		return e
	}
	defer capture.close()
	b, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	if len(b) < 44 {
		return errors.New("short WAV")
	}
	played := make(chan error, 1)
	go func() {
		for j := 0; j < 4; j++ {
			o, e := openMixerOutput()
			if e != nil {
				played <- e
				return
			}
			e = o.write(b[44:])
			if e == nil {
				e = o.finish()
			} else {
				o.close()
			}
			if e != nil {
				played <- e
				return
			}
			time.Sleep(300 * time.Millisecond)
		}
		played <- nil
	}()
	var prevIn, prevOut float64
	var near, far, cleaned []float64
	deadline := time.Now().Add(8 * time.Second)
	var captureDelta int64
	for time.Now().Before(deadline) {
		frame, ts, e := capture.read()
		if e != nil {
			return e
		}
		captureDelta = monotonicMicros() - ts
		if captureDelta < -100000 || captureDelta > 1000000 {
			return fmt.Errorf("capture timestamp not monotonic: delta=%d", captureDelta)
		}
		for i := 0; i < len(frame); i += 2 {
			v := float64(int16(binary.LittleEndian.Uint16(frame[i:])))
			y := v - prevIn + .995*prevOut
			prevIn = v
			prevOut = y
			if y > 32767 {
				y = 32767
			}
			if y < -32768 {
				y = -32768
			}
			binary.LittleEndian.PutUint16(frame[i:], uint16(int16(y)))
		}
		reference := processor.ref.samplesAt(ts, 160)
		filtered, e := processor.process(frame, ts)
		if e != nil {
			return e
		}
		for i := 0; i < 320; i += 2 {
			near = append(near, float64(int16(binary.LittleEndian.Uint16(frame[i:]))))
			far = append(far, float64(int16(binary.LittleEndian.Uint16(reference[i:]))))
			cleaned = append(cleaned, float64(int16(binary.LittleEndian.Uint16(filtered[i:]))))
		}
	}
	select {
	case e := <-played:
		if e != nil {
			return e
		}
	default:
		return errors.New("probe playback did not finish")
	}
	best := float64(0)
	bestLag := 0
	for lag := -8000; lag <= 8000; lag += 80 {
		var xy, xx, yy float64
		for i := 16000; i < len(near)-8000; i += 4 {
			j := i - lag
			if j < 0 || j >= len(far) {
				continue
			}
			x, y := near[i], far[j]
			xy += x * y
			xx += x * x
			yy += y * y
		}
		if xx > 0 && yy > 0 {
			v := math.Abs(xy / math.Sqrt(xx*yy))
			if v > best {
				best = v
				bestLag = lag
			}
		}
	}
	var n2, c2 float64
	for i := 32000; i < len(near); i++ {
		n2 += near[i] * near[i]
		c2 += cleaned[i] * cleaned[i]
	}
	fmt.Printf("{\"probe\":\"on-device synthetic reply, no audio retained\",\"capture_delta_us\":%d,\"best_echo_delay_ms\":%.1f,\"correlation\":%.3f,\"attenuation_db\":%.1f}\n", captureDelta, float64(bestLag)/16, best, 10*math.Log10(math.Max(n2, 1)/math.Max(c2, 1)))
	return nil
}
