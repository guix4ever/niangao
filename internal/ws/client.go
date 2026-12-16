package ws

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

const (
	opcodeContinuation = 0x0
	opcodeText         = 0x1
	opcodeBinary       = 0x2
	opcodeClose        = 0x8
	opcodePing         = 0x9
	opcodePong         = 0xA
)

// Conn is a minimal, spec-compliant RFC 6455 WebSocket client connection using only Go stdlib.
type Conn struct {
	netConn net.Conn
	reader  *bufio.Reader
	writeMu sync.Mutex
}

func Dial(ctx context.Context, rawURL string, extraHeaders map[string]string) (*Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}

	var useTLS bool
	var defaultPort string
	switch strings.ToLower(u.Scheme) {
	case "wss":
		useTLS = true
		defaultPort = "443"
	case "ws":
		useTLS = false
		defaultPort = "80"
	default:
		return nil, fmt.Errorf("unsupported websocket scheme: %s", u.Scheme)
	}

	host := u.Host
	if !strings.Contains(host, ":") {
		host = net.JoinHostPort(host, defaultPort)
	}

	var d net.Dialer
	rawConn, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}

	conn := rawConn
	if useTLS {
		tlsConn := tls.Client(rawConn, &tls.Config{
			ServerName: u.Hostname(),
			MinVersion: tls.VersionTLS12,
		})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, err
		}
		conn = tlsConn
	}

	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		_ = conn.Close()
		return nil, err
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes)

	reqURI := u.RequestURI()
	if reqURI == "" {
		reqURI = "/"
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "GET %s HTTP/1.1\r\n", reqURI)
	fmt.Fprintf(&sb, "Host: %s\r\n", u.Host)
	sb.WriteString("Upgrade: websocket\r\n")
	sb.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&sb, "Sec-WebSocket-Key: %s\r\n", wsKey)
	sb.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, v := range extraHeaders {
		fmt.Fprintf(&sb, "%s: %s\r\n", k, v)
	}
	sb.WriteString("\r\n")

	if _, err := conn.Write([]byte(sb.String())); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReaderSize(conn, 256*1024)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		_ = resp.Body.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("websocket handshake HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	h := sha1.New()
	h.Write([]byte(wsKey + wsGUID))
	expectedAccept := base64.StdEncoding.EncodeToString(h.Sum(nil))
	if resp.Header.Get("Sec-WebSocket-Accept") != expectedAccept {
		_ = conn.Close()
		return nil, errors.New("invalid Sec-WebSocket-Accept in handshake")
	}

	return &Conn{
		netConn: conn,
		reader:  br,
	}, nil
}

func (c *Conn) WriteText(payload []byte) error {
	return c.writeFrame(opcodeText, payload)
}

func (c *Conn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	var header [14]byte
	header[0] = 0x80 | (opcode & 0x0F) // FIN=1
	hdrLen := 2

	length := len(payload)
	switch {
	case length <= 125:
		header[1] = 0x80 | byte(length) // MASK=1
	case length <= 65535:
		header[1] = 0x80 | 126
		binary.BigEndian.PutUint16(header[2:4], uint16(length))
		hdrLen = 4
	default:
		header[1] = 0x80 | 127
		binary.BigEndian.PutUint64(header[2:10], uint64(length))
		hdrLen = 10
	}

	var maskKey [4]byte
	if _, err := rand.Read(maskKey[:]); err != nil {
		return err
	}
	copy(header[hdrLen:hdrLen+4], maskKey[:])
	hdrLen += 4

	masked := make([]byte, hdrLen+length)
	copy(masked[:hdrLen], header[:hdrLen])
	for i := 0; i < length; i++ {
		masked[hdrLen+i] = payload[i] ^ maskKey[i&3]
	}

	_, err := c.netConn.Write(masked)
	return err
}

func (c *Conn) ReadMessage() ([]byte, error) {
	var assembled []byte

	for {
		var hdr [2]byte
		if _, err := io.ReadFull(c.reader, hdr[:]); err != nil {
			return nil, err
		}
		fin := (hdr[0] & 0x80) != 0
		opcode := hdr[0] & 0x0F
		isMasked := (hdr[1] & 0x80) != 0
		payloadLen := uint64(hdr[1] & 0x7F)

		switch payloadLen {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.reader, ext[:]); err != nil {
				return nil, err
			}
			payloadLen = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.reader, ext[:]); err != nil {
				return nil, err
			}
			payloadLen = binary.BigEndian.Uint64(ext[:])
		}

		if payloadLen > 32*1024*1024 {
			return nil, fmt.Errorf("websocket frame too large: %d bytes", payloadLen)
		}

		var maskKey [4]byte
		if isMasked {
			if _, err := io.ReadFull(c.reader, maskKey[:]); err != nil {
				return nil, err
			}
		}

		frameData := make([]byte, payloadLen)
		if _, err := io.ReadFull(c.reader, frameData); err != nil {
			return nil, err
		}
		if isMasked {
			for i := range frameData {
				frameData[i] ^= maskKey[i&3]
			}
		}

		switch opcode {
		case opcodePing:
			_ = c.writeFrame(opcodePong, frameData)
			continue
		case opcodePong:
			continue
		case opcodeClose:
			_ = c.writeFrame(opcodeClose, nil)
			return nil, io.EOF
		case opcodeText, opcodeBinary, opcodeContinuation:
			assembled = append(assembled, frameData...)
			if fin {
				return assembled, nil
			}
		default:
			return nil, fmt.Errorf("unknown websocket opcode: 0x%x", opcode)
		}
	}
}

func (c *Conn) Close() error {
	_ = c.writeFrame(opcodeClose, nil)
	return c.netConn.Close()
}
