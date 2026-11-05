package providers

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"
)

type zenClientHello struct {
	cipherSuites []uint16
	extensions   []uint16
	alpn         []string
}

func TestZenAnonymousInferenceUsesOpenCodeTransportProfile(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	captured := make(chan struct {
		hello zenClientHello
		err   error
	}, 1)
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			captured <- struct {
				hello zenClientHello
				err   error
			}{err: err}
			return
		}
		defer connection.Close()
		_ = connection.SetReadDeadline(time.Now().Add(3 * time.Second))
		record, err := readTLSRecord(connection)
		hello, parseErr := parseZenClientHello(record)
		if err == nil {
			err = parseErr
		}
		captured <- struct {
			hello zenClientHello
			err   error
		}{hello: hello, err: err}
	}()

	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	vertical, err := NewZenAnonVertical(nil)
	if err != nil {
		t.Fatal(err)
	}
	vertical.provider.baseURL = "https://localhost:" + port + "/zen/v1"
	vertical.provider.now = func() time.Time { return zenFixtureNow }
	vertical.provider.newID = func(prefix string) (string, error) { return prefix + "_fixture", nil }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := vertical.Invoke(ctx, chatRequest("deepseek-v4.1-flash-free", `{"messages":[{"role":"user","content":"Reply OK."}]}`, nil)); err == nil {
		t.Fatal("anonymous invocation unexpectedly completed against the ClientHello capture endpoint")
	}

	result := <-captured
	if result.err != nil {
		t.Fatal(result.err)
	}
	wantCipherSuites := []uint16{
		4865, 4866, 4867, 49195, 49199, 49196, 49200, 52393, 52392,
		49161, 49171, 49162, 49172, 156, 157, 47, 53,
	}
	wantExtensions := []uint16{0, 23, 65281, 10, 11, 35, 16, 5, 13, 18, 51, 45, 43}
	if !slices.Equal(result.hello.cipherSuites, wantCipherSuites) {
		t.Errorf("cipher suites = %v, want %v", result.hello.cipherSuites, wantCipherSuites)
	}
	if !slices.Equal(result.hello.extensions, wantExtensions) {
		t.Errorf("extensions = %v, want %v", result.hello.extensions, wantExtensions)
	}
	if !slices.Equal(result.hello.alpn, []string{"http/1.1"}) {
		t.Errorf("ALPN = %v, want [http/1.1]", result.hello.alpn)
	}
}

func TestZenInjectedInferenceClientsRemainUnchanged(t *testing.T) {
	injected := &http.Client{Timeout: 17 * time.Second}
	provider, err := NewZen(ZenConfig{Client: injected})
	if err != nil {
		t.Fatal(err)
	}
	if provider.client != injected {
		t.Fatal("NewZen replaced its injected inference client")
	}
	vertical, err := NewZenAnonVertical(injected)
	if err != nil {
		t.Fatal(err)
	}
	if vertical.provider.client != injected {
		t.Fatal("NewZenAnonVertical replaced its injected inference client")
	}
}

func readTLSRecord(reader io.Reader) ([]byte, error) {
	header := make([]byte, 5)
	if _, err := io.ReadFull(reader, header); err != nil {
		return nil, err
	}
	if header[0] != 22 {
		return nil, fmt.Errorf("TLS record type = %d, want handshake", header[0])
	}
	size := int(binary.BigEndian.Uint16(header[3:5]))
	if size == 0 {
		return nil, fmt.Errorf("TLS record is empty")
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(reader, payload); err != nil {
		return nil, err
	}
	return append(header, payload...), nil
}

func parseZenClientHello(record []byte) (zenClientHello, error) {
	if len(record) < 9 || record[0] != 22 {
		return zenClientHello{}, fmt.Errorf("invalid TLS handshake record")
	}
	recordSize := int(binary.BigEndian.Uint16(record[3:5]))
	if recordSize != len(record)-5 {
		return zenClientHello{}, fmt.Errorf("TLS record length = %d, payload = %d", recordSize, len(record)-5)
	}
	payload := record[5:]
	if payload[0] != 1 {
		return zenClientHello{}, fmt.Errorf("TLS handshake type = %d, want ClientHello", payload[0])
	}
	handshakeSize := int(payload[1])<<16 | int(payload[2])<<8 | int(payload[3])
	if handshakeSize != len(payload)-4 {
		return zenClientHello{}, fmt.Errorf("ClientHello length = %d, payload = %d", handshakeSize, len(payload)-4)
	}
	position := 4 + 2 + 32
	if position >= len(payload) {
		return zenClientHello{}, fmt.Errorf("ClientHello ends before its session")
	}
	position += 1 + int(payload[position])
	if position+2 > len(payload) {
		return zenClientHello{}, fmt.Errorf("ClientHello ends before its cipher suites")
	}
	cipherBytes := int(binary.BigEndian.Uint16(payload[position : position+2]))
	position += 2
	if cipherBytes%2 != 0 || position+cipherBytes > len(payload) {
		return zenClientHello{}, fmt.Errorf("ClientHello cipher suites are malformed")
	}
	result := zenClientHello{cipherSuites: make([]uint16, 0, cipherBytes/2)}
	for end := position + cipherBytes; position < end; position += 2 {
		result.cipherSuites = append(result.cipherSuites, binary.BigEndian.Uint16(payload[position:position+2]))
	}
	if position >= len(payload) {
		return zenClientHello{}, fmt.Errorf("ClientHello ends before compression methods")
	}
	position += 1 + int(payload[position])
	if position+2 > len(payload) {
		return zenClientHello{}, fmt.Errorf("ClientHello ends before extensions")
	}
	extensionBytes := int(binary.BigEndian.Uint16(payload[position : position+2]))
	position += 2
	if position+extensionBytes != len(payload) {
		return zenClientHello{}, fmt.Errorf("ClientHello extension length = %d, remaining = %d", extensionBytes, len(payload)-position)
	}
	for end := position + extensionBytes; position < end; {
		if position+4 > end {
			return zenClientHello{}, fmt.Errorf("ClientHello extension header is truncated")
		}
		kind := binary.BigEndian.Uint16(payload[position : position+2])
		size := int(binary.BigEndian.Uint16(payload[position+2 : position+4]))
		position += 4
		if position+size > end {
			return zenClientHello{}, fmt.Errorf("ClientHello extension %d is truncated", kind)
		}
		value := payload[position : position+size]
		position += size
		result.extensions = append(result.extensions, kind)
		if kind == 16 {
			protocols, err := parseALPN(value)
			if err != nil {
				return zenClientHello{}, err
			}
			result.alpn = protocols
		}
	}
	return result, nil
}

func parseALPN(value []byte) ([]string, error) {
	if len(value) < 2 || int(binary.BigEndian.Uint16(value[:2])) != len(value)-2 {
		return nil, fmt.Errorf("ClientHello ALPN extension is malformed")
	}
	var protocols []string
	for position := 2; position < len(value); {
		size := int(value[position])
		position++
		if size == 0 || position+size > len(value) {
			return nil, fmt.Errorf("ClientHello ALPN protocol is malformed")
		}
		protocols = append(protocols, string(value[position:position+size]))
		position += size
	}
	return protocols, nil
}
