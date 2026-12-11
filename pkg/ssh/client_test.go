package ssh

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"strconv"
	"testing"
	"testing/iotest"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestReadSocks5ReplyPreservesSSHBanner(t *testing.T) {
	tests := map[string][]byte{
		"IPv4":   {1, 127, 0, 0, 1, 0, 22},
		"IPv6":   append(append([]byte{4}, make([]byte, 16)...), 0, 22),
		"domain": {3, 3, 's', 's', 'h', 0, 22},
	}
	const banner = "SSH-2.0-example\r\n"
	for name, address := range tests {
		t.Run(name, func(t *testing.T) {
			reply := append([]byte{5, 0, 0}, address...)
			reader := iotest.OneByteReader(bytes.NewReader(append(reply, banner...)))
			if err := readSocks5Reply(reader); err != nil {
				t.Fatal(err)
			}
			remaining, err := io.ReadAll(reader)
			if err != nil || string(remaining) != banner {
				t.Fatalf("remaining data = %q, error = %v", remaining, err)
			}
		})
	}
}

func TestExecuteTimeoutLeavesOtherSessionsUsable(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, channels, requests, err := ssh.NewServerConn(conn, config)
		if err != nil {
			return
		}
		go ssh.DiscardRequests(requests)
		for incoming := range channels {
			channel, requests, err := incoming.Accept()
			if err == nil {
				go serveTestCommand(channel, requests)
			}
		}
	}()

	host, port, _ := net.SplitHostPort(listener.Addr().String())
	portNum, _ := strconv.Atoi(port)
	client := NewClient(host, portNum, "test", "", "")
	if err := client.Connect(); err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	result, err := client.Execute("wait", time.Second)
	if err != nil || result.ExitCode != -1 || result.Error != "SSH command timed out after 1s" {
		t.Fatalf("timeout returned %+v, %v", result, err)
	}
	result, err = client.Execute("check", 5*time.Second)
	if err != nil || result.ExitCode != 7 || result.Output != "command output" {
		t.Fatalf("next command returned %+v, %v", result, err)
	}
}

func serveTestCommand(channel ssh.Channel, requests <-chan *ssh.Request) {
	defer channel.Close()
	for request := range requests {
		if request.Type != "exec" {
			request.Reply(false, nil)
			continue
		}
		var payload struct{ Command string }
		if err := ssh.Unmarshal(request.Payload, &payload); err != nil {
			request.Reply(false, nil)
			return
		}
		request.Reply(true, nil)
		if payload.Command == "wait" {
			for range requests {
			}
			return
		}
		io.WriteString(channel, "command output")
		channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{7}))
		return
	}
}
