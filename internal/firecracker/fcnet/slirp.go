//go:build linux

package fcnet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"opensbx/internal/sandbox"
)

var errBind = errors.New("slirp4netns could not bind the host port")

type apiSocket struct {
	path   string
	listen net.ListenConfig
}

func (s *apiSocket) bind(ctx context.Context, p sandbox.Port) (int, error) {
	n, err := s.candidate(ctx, p.Protocol)
	if err != nil {
		return 0, err
	}
	return n, s.forward(ctx, p, n)
}

func (s *apiSocket) forward(ctx context.Context, p sandbox.Port, host int) error {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", s.path)
	if err != nil {
		return err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	// The API handles one request per connection and waits for EOF before
	// responding. Both addresses must be explicit: the host default is 0.0.0.0.
	if _, err := fmt.Fprintf(c, `{"execute":"add_hostfwd","arguments":{"proto":%q,"host_addr":"127.0.0.1","host_port":%d,"guest_addr":%q,"guest_port":%d}}`, p.Protocol, host, guest, p.Number); err != nil {
		return err
	}
	if err := c.(*net.UnixConn).CloseWrite(); err != nil {
		return err
	}
	return readReply(c)
}

func readReply(r io.Reader) error {
	var reply struct {
		Return *struct{ ID *int }
		Error  *struct{ Desc string }
	}
	if err := json.NewDecoder(io.LimitReader(r, 4096)).Decode(&reply); err != nil {
		return fmt.Errorf("slirp4netns reply: %w", err)
	}
	if reply.Error != nil {
		if strings.HasSuffix(reply.Error.Desc, "slirp_add_hostfwd failed") {
			return errBind
		}
		return fmt.Errorf("slirp4netns: %s", reply.Error.Desc)
	}
	if reply.Return == nil || reply.Return.ID == nil || *reply.Return.ID < 0 {
		return errors.New("missing slirp4netns forwarding ID")
	}
	return nil
}
