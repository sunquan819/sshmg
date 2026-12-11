package ssh

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

type JumpServer struct {
	Host     string
	Port     int
	User     string
	Password string
	Key      string
}

type Client struct {
	Host         string
	Port         int
	Username     string
	Password     string
	PrivateKey   string
	JumpEnabled  bool
	JumpHost     string
	JumpPort     int
	JumpUser     string
	JumpPassword string
	JumpKey      string
	JumpChain    []JumpServer
	ProxyEnabled bool
	ProxyType    string
	ProxyHost    string
	ProxyPort    int
	client       *ssh.Client
	jumpClients  []*ssh.Client
	mu           sync.RWMutex
}

type SessionConfig struct {
	Cmd     string
	Env     map[string]string
	Timeout time.Duration
}

type SessionResult struct {
	Output   string
	Error    string
	ExitCode int
}

func NewClient(host string, port int, username, password, privateKey string) *Client {
	return &Client{
		Host:       host,
		Port:       port,
		Username:   username,
		Password:   password,
		PrivateKey: privateKey,
	}
}

func (c *Client) Connect() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.closeConnections()

	if c.JumpEnabled && (len(c.JumpChain) > 0 || c.JumpHost != "") {
		return c.connectViaJump()
	}

	return c.connectDirect()
}

func (c *Client) connectDirect() error {
	config := &ssh.ClientConfig{
		User: c.Username,
		Auth: []ssh.AuthMethod{},
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			return nil
		},
		Timeout: 10 * time.Second,
	}

	if c.PrivateKey != "" {
		signer, err := ssh.ParsePrivateKey([]byte(c.PrivateKey))
		if err != nil {
			return fmt.Errorf("failed to parse private key: %w", err)
		}
		config.Auth = append(config.Auth, ssh.PublicKeys(signer))
	} else if c.Password != "" {
		config.Auth = append(config.Auth, ssh.Password(c.Password))
	}

	addr := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))

	var conn net.Conn
	var err error

	if c.ProxyEnabled && c.ProxyHost != "" {
		log.Printf("[SSH] 连接代理: %s:%d -> %s (类型: %s)", c.ProxyHost, c.ProxyPort, addr, c.ProxyType)
		conn, err = c.dialViaProxy(addr)
	} else {
		log.Printf("[SSH] 直连: %s", addr)
		// 加 10s TCP 拨号 timeout,避免对端不可达时永久阻塞
		conn, err = net.DialTimeout("tcp", addr, 10*time.Second)
	}

	if err != nil {
		log.Printf("[SSH] TCP拨号失败 %s: %v", addr, err)
		return fmt.Errorf("failed to connect: %w", err)
	}
	log.Printf("[SSH] TCP连接建立 %s,开始 SSH 握手...", addr)

	// 启用 TCP keepalive,防止中间设备(NAT/防火墙)静默断开连接
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		tcpConn.SetKeepAlive(true)
		tcpConn.SetKeepAlivePeriod(30 * time.Second)
	}

	// SSH 握手整体加 timeout(底层 net.Conn 也要 deadline,否则协议层可能永久阻塞)
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	defer conn.SetDeadline(time.Time{})

	client, chans, reqs, err := ssh.NewClientConn(conn, addr, config)
	if err != nil {
		log.Printf("[SSH] SSH握手失败 %s: %v", addr, err)
		return fmt.Errorf("failed to start ssh handshake: %w", err)
	}
	log.Printf("[SSH] SSH握手成功 %s", addr)

	c.client = ssh.NewClient(client, chans, reqs)
	return nil
}

func (c *Client) dialViaProxy(addr string) (net.Conn, error) {
	proxyAddr := net.JoinHostPort(c.ProxyHost, strconv.Itoa(c.ProxyPort))

	switch c.ProxyType {
	case "socks5":
		return c.dialSocks5Proxy(proxyAddr, addr)
	case "http":
		return c.dialHttpProxy(proxyAddr, addr)
	default:
		return c.dialSocks5Proxy(proxyAddr, addr)
	}
}

func (c *Client) dialSocks5Proxy(proxyAddr, targetAddr string) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", proxyAddr, 10*time.Second)
	if err != nil {
		return nil, err
	}
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		tcpConn.SetKeepAlive(true)
		tcpConn.SetKeepAlivePeriod(30 * time.Second)
	}

	conn.SetDeadline(time.Now().Add(10 * time.Second))
	defer conn.SetDeadline(time.Time{})
	buf := []byte{5, 1, 0}
	if _, err := conn.Write(buf); err != nil {
		conn.Close()
		return nil, err
	}

	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil {
		conn.Close()
		return nil, err
	}

	if resp[0] != 5 || resp[1] != 0 {
		conn.Close()
		return nil, fmt.Errorf("socks5 auth failed")
	}

	req, err := socks5ConnectRequest(targetAddr)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if _, err := conn.Write(req); err != nil {
		conn.Close()
		return nil, err
	}

	if err := readSocks5Reply(conn); err != nil {
		conn.Close()
		return nil, err
	}

	return conn, nil
}

func readSocks5Reply(r io.Reader) error {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return err
	}
	if header[0] != 5 || header[1] != 0 {
		return fmt.Errorf("SOCKS5 connect failed: reply code %d", header[1])
	}

	var addressLen int64
	switch header[3] {
	case 1:
		addressLen = net.IPv4len
	case 4:
		addressLen = net.IPv6len
	case 3:
		var length [1]byte
		if _, err := io.ReadFull(r, length[:]); err != nil {
			return err
		}
		addressLen = int64(length[0])
	default:
		return fmt.Errorf("invalid SOCKS5 address type %d", header[3])
	}
	_, err := io.CopyN(io.Discard, r, addressLen+2)
	return err
}

type bufferedProxyConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedProxyConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

func (c *Client) dialHttpProxy(proxyAddr, targetAddr string) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", proxyAddr, 10*time.Second)
	if err != nil {
		return nil, err
	}
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		tcpConn.SetKeepAlive(true)
		tcpConn.SetKeepAlivePeriod(30 * time.Second)
	}

	conn.SetDeadline(time.Now().Add(10 * time.Second))
	defer conn.SetDeadline(time.Time{})
	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", targetAddr, targetAddr)
	if _, err := conn.Write([]byte(req)); err != nil {
		conn.Close()
		return nil, err
	}

	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		conn.Close()
		return nil, err
	}

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		conn.Close()
		return nil, fmt.Errorf("HTTP proxy connect failed: %s", response.Status)
	}

	return &bufferedProxyConn{Conn: conn, reader: reader}, nil
}

func socks5ConnectRequest(addr string) ([]byte, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	portNum, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return nil, err
	}

	request := []byte{5, 1, 0}
	ip := net.ParseIP(host)
	switch {
	case ip.To4() != nil:
		request = append(append(request, 1), ip.To4()...)
	case ip != nil:
		request = append(append(request, 4), ip.To16()...)
	case len(host) > 0 && len(host) <= 255:
		request = append(append(request, 3, byte(len(host))), host...)
	default:
		return nil, fmt.Errorf("invalid SOCKS5 target host")
	}
	return binary.BigEndian.AppendUint16(request, uint16(portNum)), nil
}

func (c *Client) connectViaJump() error {
	var jumpServers []JumpServer

	log.Printf("[SSH] JumpChain长度: %d, JumpHost: %s, JumpEnabled: %v", len(c.JumpChain), c.JumpHost, c.JumpEnabled)

	if len(c.JumpChain) > 0 {
		jumpServers = c.JumpChain
		for i, j := range jumpServers {
			log.Printf("[SSH] 跳板机链 %d: %s:%d user:%s", i+1, j.Host, j.Port, j.User)
		}
	} else if c.JumpHost != "" {
		jumpServers = []JumpServer{
			{Host: c.JumpHost, Port: c.JumpPort, User: c.JumpUser, Password: c.JumpPassword, Key: c.JumpKey},
		}
		log.Printf("[SSH] 使用旧方式跳板机: %s:%d", c.JumpHost, c.JumpPort)
	}

	if len(jumpServers) == 0 {
		return fmt.Errorf("no jump servers configured")
	}

	log.Printf("[SSH] 连接 %d 级跳板机", len(jumpServers))

	var currentClient *ssh.Client
	var transport net.Conn
	defer func() {
		if c.client == nil {
			c.closeConnections()
		} else {
			transport.SetDeadline(time.Time{})
		}
	}()

	for i, jump := range jumpServers {
		log.Printf("[SSH] 跳板机 %d: %s:%d", i+1, jump.Host, jump.Port)

		jumpConfig := &ssh.ClientConfig{
			User: jump.User,
			Auth: []ssh.AuthMethod{},
			HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
				return nil
			},
			Timeout: 10 * time.Second,
		}

		if jump.Key != "" {
			signer, err := ssh.ParsePrivateKey([]byte(jump.Key))
			if err != nil {
				return fmt.Errorf("failed to parse jump private key: %w", err)
			}
			jumpConfig.Auth = append(jumpConfig.Auth, ssh.PublicKeys(signer))
		} else if jump.Password != "" {
			jumpConfig.Auth = append(jumpConfig.Auth, ssh.Password(jump.Password))
		}

		jumpAddr := net.JoinHostPort(jump.Host, strconv.Itoa(jump.Port))

		var conn net.Conn
		var err error
		if currentClient == nil {
			if c.ProxyEnabled && c.ProxyHost != "" {
				conn, err = c.dialViaProxy(jumpAddr)
			} else {
				conn, err = net.DialTimeout("tcp", jumpAddr, 10*time.Second)
			}
			if err != nil {
				return fmt.Errorf("failed to connect to jump server %s: %w", jump.Host, err)
			}
			transport = conn
			if tc, ok := conn.(*net.TCPConn); ok {
				tc.SetKeepAlive(true)
				tc.SetKeepAlivePeriod(30 * time.Second)
			}
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			conn, err = currentClient.DialContext(ctx, "tcp", jumpAddr)
			cancel()
			if err != nil {
				return fmt.Errorf("failed to dial jump server %s via previous jump: %w", jump.Host, err)
			}
		}
		transport.SetDeadline(time.Now().Add(15 * time.Second))
		sshConn, chans, reqs, err := ssh.NewClientConn(conn, jumpAddr, jumpConfig)
		if err != nil {
			return fmt.Errorf("failed to establish SSH connection to jump server %s: %w", jump.Host, err)
		}
		transport.SetDeadline(time.Time{})
		currentClient = ssh.NewClient(sshConn, chans, reqs)
		c.jumpClients = append(c.jumpClients, currentClient)
	}

	log.Printf("[SSH] 跳板机连接完成，准备连接目标服务器: %s:%d", c.Host, c.Port)

	targetAddr := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))

	targetConfig := &ssh.ClientConfig{
		User: c.Username,
		Auth: []ssh.AuthMethod{},
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			return nil
		},
		Timeout: 10 * time.Second,
	}

	if c.PrivateKey != "" {
		signer, err := ssh.ParsePrivateKey([]byte(c.PrivateKey))
		if err != nil {
			return fmt.Errorf("failed to parse private key: %w", err)
		}
		targetConfig.Auth = append(targetConfig.Auth, ssh.PublicKeys(signer))
	} else if c.Password != "" {
		targetConfig.Auth = append(targetConfig.Auth, ssh.Password(c.Password))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	conn, err := currentClient.DialContext(ctx, "tcp", targetAddr)
	cancel()
	if err != nil {
		return fmt.Errorf("failed to connect to target via jump: %w", err)
	}

	transport.SetDeadline(time.Now().Add(15 * time.Second))
	sshConn, chans, reqs, err := ssh.NewClientConn(conn, targetAddr, targetConfig)
	if err != nil {
		return fmt.Errorf("failed to establish SSH connection via jump: %w", err)
	}

	c.client = ssh.NewClient(sshConn, chans, reqs)
	return nil
}

func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeConnections()
}

func (c *Client) closeConnections() error {
	var err error
	if c.client != nil {
		err = c.client.Close()
		c.client = nil
	}
	for i := len(c.jumpClients) - 1; i >= 0; i-- {
		c.jumpClients[i].Close()
	}
	c.jumpClients = nil
	return err
}

func (c *Client) GetNativeClient() (*ssh.Client, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.client == nil {
		return nil, fmt.Errorf("not connected")
	}
	return c.client, nil
}

func (c *Client) IsConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.client != nil
}

func (c *Client) Execute(cmd string, timeout time.Duration) (*SessionResult, error) {
	c.mu.RLock()
	client := c.client
	c.mu.RUnlock()

	if client == nil {
		return nil, fmt.Errorf("not connected")
	}

	if timeout <= 0 {
		return executeOnClient(context.Background(), client, cmd, nil)
	}

	type outcome struct {
		result *SessionResult
		err    error
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ready := make(chan *ssh.Session)
	finished := make(chan outcome, 1)
	go func() {
		result, err := executeOnClient(ctx, client, cmd, ready)
		finished <- outcome{result: result, err: err}
	}()
	var session *ssh.Session
	select {
	case result := <-finished:
		return result.result, result.err
	case session = <-ready:
	case <-ctx.Done():
		return nil, fmt.Errorf("opening SSH session timed out: %w", ctx.Err())
	}
	select {
	case result := <-finished:
		return result.result, result.err
	case <-ctx.Done():
		go session.Close()
		return &SessionResult{ExitCode: -1, Error: fmt.Sprintf("SSH command timed out after %s", timeout)}, nil
	}
}

func executeOnClient(ctx context.Context, client *ssh.Client, cmd string, ready chan<- *ssh.Session) (*SessionResult, error) {
	session, err := client.NewSession()
	if err != nil {
		if _, rejected := err.(*ssh.OpenChannelError); rejected {
			return &SessionResult{ExitCode: -1, Error: err.Error()}, nil
		}
		return nil, fmt.Errorf("failed to create session: %w", err)
	}
	defer session.Close()
	if ready != nil {
		select {
		case ready <- session:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return collectSessionResult(session.CombinedOutput(cmd)), nil
}

func collectSessionResult(output []byte, err error) *SessionResult {
	result := &SessionResult{Output: string(output)}
	if err != nil {
		if exitErr, ok := err.(*ssh.ExitError); ok {
			result.ExitCode = exitErr.ExitStatus()
			result.Error = exitErr.Error()
		} else {
			result.Error = err.Error()
			result.ExitCode = -1
		}
	}

	return result
}

func (c *Client) StartShell() (*ssh.Session, io.ReadWriteCloser, error) {
	c.mu.RLock()
	client := c.client
	c.mu.RUnlock()

	if client == nil {
		return nil, nil, fmt.Errorf("not connected")
	}

	session, err := client.NewSession()
	if err != nil {
		return nil, nil, err
	}

	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}

	if err := session.RequestPty("xterm-256color", 80, 40, modes); err != nil {
		session.Close()
		return nil, nil, err
	}

	stdin, err := session.StdinPipe()
	if err != nil {
		session.Close()
		return nil, nil, err
	}

	stdout, err := session.StdoutPipe()
	if err != nil {
		session.Close()
		return nil, nil, err
	}

	if err := session.Shell(); err != nil {
		session.Close()
		return nil, nil, err
	}

	return session, &rwCloser{stdin: stdin, stdout: stdout, session: session}, nil
}

type rwCloser struct {
	stdin   io.WriteCloser
	stdout  io.Reader
	session *ssh.Session
}

func (r *rwCloser) Read(p []byte) (n int, err error) {
	return r.stdout.Read(p)
}

func (r *rwCloser) Write(p []byte) (n int, err error) {
	return r.stdin.Write(p)
}

func (r *rwCloser) Close() error {
	r.stdin.Close()
	return r.session.Close()
}

func (c *Client) TestConnection() error {
	result, err := c.Execute("echo 'connection test'", 5*time.Second)
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("connection test failed: %s", result.Error)
	}
	return nil
}

func (c *Client) DynamicPortForward(localPort int) (int, error) {
	if c.client == nil {
		if err := c.Connect(); err != nil {
			return 0, err
		}
	}

	listener, err := c.client.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("failed to create listener: %w", err)
	}

	port := listener.Addr().(*net.TCPAddr).Port

	go func() {
		defer listener.Close()
		for {
			localConn, err := listener.Accept()
			if err != nil {
				break
			}
			go func() {
				defer localConn.Close()
				remoteConn, err := c.client.Dial("tcp", "127.0.0.1:80")
				if err != nil {
					return
				}
				defer remoteConn.Close()
				go io.Copy(remoteConn, localConn)
				go io.Copy(localConn, remoteConn)
			}()
		}
	}()

	log.Printf("Dynamic port forward started on local port %d -> remote", port)
	return port, nil
}

func (c *Client) LocalPortForward(remoteHost string, remotePort int) (int, error) {
	if c.client == nil {
		if err := c.Connect(); err != nil {
			return 0, err
		}
	}

	listener, err := c.client.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("failed to listen on local port: %w", err)
	}

	go func() {
		for {
			localConn, err := listener.Accept()
			if err != nil {
				break
			}
			go func() {
				targetAddr := fmt.Sprintf("%s:%d", remoteHost, remotePort)
				remoteConn, err := c.client.Dial("tcp", targetAddr)
				if err != nil {
					localConn.Close()
					return
				}
				go func() {
					io.Copy(localConn, remoteConn)
					localConn.Close()
					remoteConn.Close()
				}()
				go func() {
					io.Copy(remoteConn, localConn)
					remoteConn.Close()
					localConn.Close()
				}()
			}()
		}
	}()

	return listener.Addr().(*net.TCPAddr).Port, nil
}
