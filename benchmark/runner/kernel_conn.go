package runner

import (
	"fmt"
	"net"
	"sync"
	"time"
)

// KernelWriteEvidence describes one successful or failed net.Conn.Write call.
// ReturnedAt is sampled after the underlying Write returns. The caller must
// still establish that this write contained the final response byte.
type KernelWriteEvidence struct {
	StartedAt  time.Time `json:"started_at"`
	ReturnedAt time.Time `json:"returned_at"`
	N          int       `json:"n"`
	Err        string    `json:"error,omitempty"`
	TotalBytes int64     `json:"total_bytes"`
}

// KernelWriteConn observes connection writes without changing their behavior.
// It supplies final-byte evidence only when integrated with response framing;
// a wrapper around arbitrary writes is not, by itself, a server timer.
type KernelWriteConn struct {
	net.Conn
	now      func() time.Time
	observer func(KernelWriteEvidence)
	mu       sync.Mutex
	total    int64
}

// WrapKernelWriteConn wraps a connection and calls observer after every Write
// returns. The observer must not retain translation content.
func WrapKernelWriteConn(conn net.Conn, now func() time.Time, observer func(KernelWriteEvidence)) *KernelWriteConn {
	if now == nil {
		now = time.Now
	}
	return &KernelWriteConn{Conn: conn, now: now, observer: observer}
}

// Write delegates to the underlying connection and records the return time.
func (c *KernelWriteConn) Write(p []byte) (int, error) {
	started := c.now()
	n, err := c.Conn.Write(p)
	returned := c.now()
	c.mu.Lock()
	c.total += int64(n)
	total := c.total
	c.mu.Unlock()
	if c.observer != nil {
		c.observer(KernelWriteEvidence{StartedAt: started, ReturnedAt: returned, N: n, Err: ErrorString(err), TotalBytes: total})
	}
	return n, err
}

// NewKernelServerTiming combines exact header-parse evidence with a connection
// write that the server has identified as containing the final response byte.
// It refuses failed, empty, or unidentified final writes.
func NewKernelServerTiming(headersParsed time.Time, headersEvidence string, write KernelWriteEvidence, finalResponseByte bool) ServerTiming {
	timing := ServerTiming{
		Basis: TimingKernelFinalByte, HeadersParsedAt: headersParsed,
		FinalByteAt: write.ReturnedAt, FinalByteHandedToKernel: finalResponseByte && write.N > 0 && write.Err == "",
		HeadersParsedEvidence: headersEvidence,
		FinalByteEvidence:     fmt.Sprintf("net.Conn.Write returned n=%d err=%q total=%d final_response_byte=%t", write.N, write.Err, write.TotalBytes, finalResponseByte),
	}
	if finalResponseByte && write.N > 0 && write.Err == "" {
		timing.DurationNanos = write.ReturnedAt.Sub(headersParsed).Nanoseconds()
	}
	return timing
}
