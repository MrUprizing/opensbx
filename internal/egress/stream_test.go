package egress

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStreamWindowRoundTrip(t *testing.T) {
	for _, mode := range []string{"consume", "stall", "cancel"} {
		synctest.Test(t, func(t *testing.T) {
			p := testProxy(t)
			payload := bytes.Repeat([]byte("0123456789abcdef"), blockSize)
			p.dial = func(context.Context, string, string) (net.Conn, error) {
				a, b := net.Pipe()
				go func() {
					defer b.Close()
					req, err := http.ReadRequest(bufio.NewReader(b))
					if !assert.NoError(t, err) {
						return
					}
					body, err := io.ReadAll(req.Body)
					assert.NoError(t, err)
					assert.Equal(t, payload, body)
					_, _ = fmt.Fprintf(b, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", len(payload))
					_, _ = b.Write(payload)
				}()
				return a, nil
			}
			host, guest := net.Pipe()
			defer guest.Close()
			ready := make(chan struct{})
			go func() { defer host.Close(); p.multiplex(t.Context(), host, ready) }()
			require.NoError(t, guest.SetDeadline(time.Now().Add(time.Minute)))
			require.NoError(t, binary.Write(guest, binary.BigEndian, [2]uint32{}))
			<-ready
			header := fmt.Sprintf("POST http://ok.example/ HTTP/1.1\r\nHost: ok.example\r\nContent-Length: %d\r\n\r\n", len(payload))
			input := append([]byte(header), payload...)
			available := windowBlocks * blockSize
			var output bytes.Buffer
			var consumed int
			start := time.Now()
			for {
				for len(input) != 0 && available > 0 {
					n := min(len(input), available, 17003)
					require.NoError(t, binary.Write(guest, binary.BigEndian, [2]uint32{1, uint32(n)}))
					_, err := guest.Write(input[:n])
					require.NoError(t, err)
					input = input[n:]
					available -= n
				}
				var frame [2]uint32
				require.NoError(t, binary.Read(guest, binary.BigEndian, &frame))
				require.EqualValues(t, 1, frame[0])
				if frame[1] == 0 {
					break
				}
				if frame[1] == creditFrame {
					available += blockSize
					continue
				}
				n, err := io.CopyN(&output, guest, int64(frame[1]))
				require.NoError(t, err)
				consumed += int(n)
				if mode == "cancel" && output.Len() == windowBlocks*blockSize {
					synctest.Wait()
					require.NoError(t, binary.Write(guest, binary.BigEndian, [2]uint32{1, 0}))
				}
				if consumed >= blockSize && mode == "consume" {
					require.NoError(t, binary.Write(guest, binary.BigEndian, [2]uint32{1, creditFrame}))
					consumed -= blockSize
				}
			}
			require.Empty(t, input)
			if mode != "consume" {
				if mode == "cancel" {
					require.Zero(t, time.Since(start))
				} else {
					require.Equal(t, 30*time.Second, time.Since(start))
				}
				require.Equal(t, windowBlocks*blockSize, output.Len())
			} else {
				resp, err := http.ReadResponse(bufio.NewReader(&output), nil)
				require.NoError(t, err)
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.Equal(t, payload, body)
			}
		})
	}
}

func TestStreamRejectsOverflowAndLostCreditChannel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := relayStream{wake: make(chan struct{}, 1), stop: cancel}
	for range windowBlocks {
		s.enqueue(make([]byte, blockSize))
	}
	require.NoError(t, ctx.Err())
	s.enqueue([]byte("x"))
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	go func() { _, _ = io.Copy(io.Discard, b) }()
	s.upload(t.Context(), a, 1, func(id, n uint32, data []byte) error {
		require.EqualValues(t, creditFrame, n)
		return io.ErrClosedPipe
	})
	require.Equal(t, (windowBlocks-1)*blockSize, s.uncredited)
}
