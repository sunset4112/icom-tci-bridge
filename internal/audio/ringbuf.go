package audio

import "sync"

// SampleRingBuffer is a thread-safe circular buffer for mono float32 audio samples.
// On overflow, oldest samples are overwritten so real-time audio producers never block.
type SampleRingBuffer struct {
	mu    sync.Mutex
	buf   []float32
	cap   int
	head  int // read index
	tail  int // write index
	count int
}

// NewSampleRingBuffer creates a ring buffer with the given sample capacity.
func NewSampleRingBuffer(capacity int) *SampleRingBuffer {
	if capacity <= 0 {
		capacity = 48000
	}
	return &SampleRingBuffer{
		buf: make([]float32, capacity),
		cap: capacity,
	}
}

// Capacity returns the total sample capacity of the ring buffer.
func (r *SampleRingBuffer) Capacity() int {
	return r.cap
}

// Available returns the number of unread samples currently stored.
func (r *SampleRingBuffer) Available() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
}

// Clear discards all buffered samples.
func (r *SampleRingBuffer) Clear() {
	r.mu.Lock()
	r.head = 0
	r.tail = 0
	r.count = 0
	r.mu.Unlock()
}

// Write appends samples into the buffer. If the buffer overflows, the oldest samples are dropped.
func (r *SampleRingBuffer) Write(samples []float32) {
	if len(samples) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(samples) >= r.cap {
		// Keep only the newest r.cap samples
		copy(r.buf, samples[len(samples)-r.cap:])
		r.head = 0
		r.tail = 0
		r.count = r.cap
		return
	}

	overflow := (r.count + len(samples)) - r.cap
	if overflow > 0 {
		r.head = (r.head + overflow) % r.cap
		r.count -= overflow
	}

	first := r.cap - r.tail
	if first >= len(samples) {
		copy(r.buf[r.tail:], samples)
		r.tail = (r.tail + len(samples)) % r.cap
	} else {
		copy(r.buf[r.tail:], samples[:first])
		copy(r.buf[0:], samples[first:])
		r.tail = len(samples) - first
	}
	r.count += len(samples)
}

// Read reads up to len(dst) samples into dst and returns the number of samples actually read.
func (r *SampleRingBuffer) Read(dst []float32) int {
	if len(dst) == 0 {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	n := len(dst)
	if n > r.count {
		n = r.count
	}
	if n == 0 {
		return 0
	}

	first := r.cap - r.head
	if first >= n {
		copy(dst[:n], r.buf[r.head:r.head+n])
		r.head = (r.head + n) % r.cap
	} else {
		copy(dst[:first], r.buf[r.head:])
		copy(dst[first:n], r.buf[:n-first])
		r.head = n - first
	}
	r.count -= n
	return n
}

// ReadExactOrZero reads len(dst) samples if available; otherwise reads whatever is available
// and pads the remainder with zeros. Returns the number of real (non-padded) samples read.
func (r *SampleRingBuffer) ReadExactOrZero(dst []float32) int {
	n := r.Read(dst)
	for i := n; i < len(dst); i++ {
		dst[i] = 0
	}
	return n
}
