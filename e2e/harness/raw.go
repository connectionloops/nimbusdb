package harness

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

// rawRequest speaks the NATS protocol itself: it subscribes to an inbox, sends the request and returns the message that
// arrives there.
func rawRequest(server string, msg *nats.Msg) (headerSize int, reply string, err error) {
	address, err := url.Parse(server)
	if err != nil {
		return 0, "", err
	}
	conn, err := net.DialTimeout("tcp", address.Host, 5*time.Second)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		return 0, "", err
	}

	var header strings.Builder
	header.WriteString("NATS/1.0\r\n")
	for name, values := range msg.Header {
		for _, value := range values {
			fmt.Fprintf(&header, "%s: %s\r\n", name, value)
		}
	}
	header.WriteString("\r\n")
	inbox := nats.NewInbox()
	_, err = fmt.Fprintf(conn, "CONNECT {\"verbose\":false,\"headers\":true,\"no_responders\":true}\r\nSUB %s 1\r\nHPUB %s %s %d %d\r\n%s%s\r\n",
		inbox, msg.Subject, inbox, header.Len(), header.Len()+len(msg.Data), header.String(), msg.Data)
	if err != nil {
		return 0, "", err
	}

	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return 0, "", err
		}
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "INFO ") || line == "PING" || line == "PONG" {
			continue
		}
		var subject string
		var subscription, size int
		if _, err := fmt.Sscanf(line, "HMSG %s %d %d %d", &subject, &subscription, &headerSize, &size); err != nil {
			return 0, "", fmt.Errorf("NATS sent %q, want a message with headers", line)
		}
		content := make([]byte, size)
		_, err = io.ReadFull(reader, content)
		return headerSize, string(content), err
	}
}
