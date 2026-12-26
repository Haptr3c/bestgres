package oauth

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"time"
)

const (
	// SocketPath is where the library in PostgreSQL connects, see images/postgres/validator. Only the
	// user of PostgreSQL can open the directory and the socket.
	SocketPath = "/run/postgresql/.bestgres-oauth"

	// PostgreSQL accepts at most 64 KiB for a message during authentication
	maxRequest     = 1 << 17
	requestTimeout = 8 * time.Second
	maxConcurrent  = 100
)

// Authorize decides about a login. The identity goes to the log of PostgreSQL, also when err says
// why the login is refused.
type Authorize func(ctx context.Context, role, token string) (identity string, err error)

// Listen creates the socket
func Listen(path string) (net.Listener, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

// Serve answers the library in PostgreSQL. A request is the role and the token, each followed by a
// zero byte. The answer is "+" or "-", then the identity and the reason, each followed by a zero byte.
func Serve(listener net.Listener, authorize Authorize) {
	slots := make(chan struct{}, maxConcurrent)
	for {
		connection, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			log.Printf("OAuth: %v", err)
			time.Sleep(time.Second)
			continue
		}
		slots <- struct{}{}
		go func() {
			defer func() { <-slots }()
			answer(connection, authorize)
		}()
	}
}

func answer(connection net.Conn, authorize Authorize) {
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(requestTimeout))
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()

	role, token, err := readRequest(connection)
	if err != nil {
		log.Printf("OAuth: bad request: %v", err)
		return
	}
	identity, err := authorize(ctx, role, token)
	verdict, reason := "+", ""
	if err != nil {
		verdict, reason = "-", err.Error()
	}
	clean := func(text string) string { return strings.ReplaceAll(text, "\x00", "") }
	_, _ = io.WriteString(connection, verdict+clean(identity)+"\x00"+clean(reason)+"\x00")
}

func readRequest(reader io.Reader) (role, token string, err error) {
	request, buffer := []byte{}, make([]byte, 8192)
	for bytes.Count(request, []byte{0}) < 2 {
		n, err := reader.Read(buffer)
		request = append(request, buffer[:n]...)
		if len(request) > maxRequest {
			return "", "", errors.New("too long")
		}
		if err != nil && bytes.Count(request, []byte{0}) < 2 {
			return "", "", err
		}
	}
	parts := strings.Split(string(request), "\x00")
	if len(parts) != 3 || parts[2] != "" || parts[0] == "" || parts[1] == "" {
		return "", "", errors.New("not a role and a token")
	}
	return parts[0], parts[1], nil
}
