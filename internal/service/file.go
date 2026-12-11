package service

import (
	"encoding/base64"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
	"time"

	"deploy-manager/internal/model"
	sshPkg "deploy-manager/pkg/ssh"
)

type FileService struct{}

var FileSvc = &FileService{}

type FileInfo struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	IsDir   bool      `json:"is_dir"`
	ModTime time.Time `json:"mod_time"`
	Mode    string    `json:"mode"`
}

func (s *FileService) ListFiles(server *model.Server, path string) ([]FileInfo, error) {
	path = strings.ReplaceAll(path, "\\", "/")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	cmd := "LC_ALL=C ls -la -- " + quoteRemotePath(path)
	output, err := SSHSvc.ExecuteCommand(server, cmd, 15*time.Second)
	if err != nil {
		return nil, fmt.Errorf("cannot list remote directory: %w: %s", err, strings.TrimSpace(output))
	}

	files := make([]FileInfo, 0)
	lines := strings.Split(output, "\n")
	for _, line := range lines {
		info := parseLsLine(line, path)
		if info != nil {
			files = append(files, *info)
		}
	}

	return files, nil
}

var lsEntryPattern = regexp.MustCompile(`^(\S+)\s+\S+\s+\S+\s+\S+\s+(\d+)\s+\S+\s+\S+\s+\S+ (.+)$`)

func parseLsLine(line, basePath string) *FileInfo {
	fields := lsEntryPattern.FindStringSubmatch(line)
	if fields == nil {
		return nil
	}

	mode := fields[1]
	if len(mode) < 10 {
		return nil
	}

	name := fields[3]

	// Skip . and ..
	if name == "." || name == ".." {
		return nil
	}

	// Check if it's a directory or symlink
	isDir := mode[0] == 'd' || mode[0] == 'l'

	if mode[0] == 'l' {
		name, _, _ = strings.Cut(name, " -> ")
	}

	size := int64(0)
	if !isDir {
		size = parseInt64(fields[2])
	}

	path := basePath
	if !strings.HasSuffix(path, "/") {
		path += "/"
	}
	path += name

	return &FileInfo{
		Name:  name,
		Path:  path,
		Size:  size,
		IsDir: isDir,
		Mode:  mode,
	}
}

func parseInt64(s string) int64 {
	var n int64
	fmt.Sscanf(s, "%d", &n)
	return n
}

func quoteRemotePath(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func (s *FileService) ReadFile(server *model.Server, path string, limit int64) (string, error) {
	var cmd string
	if limit > 0 {
		cmd = fmt.Sprintf(`head -c %d -- %s`, limit, quoteRemotePath(path))
	} else {
		cmd = fmt.Sprintf(`cat -- %s`, quoteRemotePath(path))
	}

	return SSHSvc.ExecuteCommand(server, cmd, 30*time.Second)
}

func (s *FileService) WriteFile(server *model.Server, path, content string) error {
	return s.WriteFileFromReader(server, path, strings.NewReader(content))
}

func (s *FileService) WriteFileFromReader(server *model.Server, path string, content io.Reader) error {
	client, err := SSHSvc.GetClient(server)
	if err != nil {
		return err
	}
	return writeRemoteFile(client, path, content, false)
}

func (s *FileService) DeleteFile(server *model.Server, path string) error {
	cmd := fmt.Sprintf(`rm -rf -- %s`, quoteRemotePath(path))
	_, err := SSHSvc.ExecuteCommand(server, cmd, 10*time.Second)
	return err
}

func (s *FileService) CreateDirectory(server *model.Server, path string) error {
	cmd := fmt.Sprintf(`mkdir -p -- %s`, quoteRemotePath(path))
	_, err := SSHSvc.ExecuteCommand(server, cmd, 10*time.Second)
	return err
}

func (s *FileService) MoveFile(server *model.Server, src, dst string) error {
	cmd := fmt.Sprintf(`mv -- %s %s`, quoteRemotePath(src), quoteRemotePath(dst))
	_, err := SSHSvc.ExecuteCommand(server, cmd, 10*time.Second)
	return err
}

func (s *FileService) CopyFile(server *model.Server, src, dst string) error {
	cmd := fmt.Sprintf(`cp -r -- %s %s`, quoteRemotePath(src), quoteRemotePath(dst))
	_, err := SSHSvc.ExecuteCommand(server, cmd, 10*time.Second)
	return err
}

func (s *FileService) UploadFile(server *model.Server, remotePath string, data io.Reader) (string, error) {
	client, err := SSHSvc.NewConnectedClient(server)
	if err != nil {
		return "", err
	}

	defer client.Close()

	actualPath, err := s.getUniqueFilePath(client, remotePath)
	if err != nil {
		return "", err
	}

	if err := writeRemoteFile(client, actualPath, data, true); err != nil {
		return "", err
	}
	return actualPath, nil
}

func writeRemoteFile(connection *sshPkg.Client, remotePath string, content io.Reader, exclusive bool) error {
	client, err := connection.GetNativeClient()
	if err != nil {
		return err
	}
	session, err := client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()

	cmd := "cat > " + quoteRemotePath(remotePath)
	if exclusive {
		cmd = "set -C; " + cmd
	}
	session.Stdin = content
	output, err := session.CombinedOutput(cmd)
	if err != nil {
		return fmt.Errorf("remote write failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func (s *FileService) getUniqueFilePath(client *sshPkg.Client, path string) (string, error) {
	path = strings.ReplaceAll(path, "\\", "/")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	checkCmd := fmt.Sprintf(`(test -e %[1]s || test -L %[1]s) && echo exists || echo notexists`, quoteRemotePath(path))
	result, err := client.Execute(checkCmd, 5*time.Second)
	if err != nil {
		return "", err
	}

	if result.Error != "" {
		return "", fmt.Errorf("check remote filename: %s", result.Error)
	}
	if strings.TrimSpace(result.Output) == "notexists" {
		return path, nil
	}

	lastSlash := strings.LastIndex(path, "/")
	dir := path[:lastSlash]
	baseName := path[lastSlash+1:]

	ext := ""
	if idx := strings.LastIndex(baseName, "."); idx > 0 {
		ext = baseName[idx:]
		baseName = baseName[:idx]
	}

	for i := 1; i <= 100; i++ {
		newName := fmt.Sprintf("%s(%d)%s", baseName, i, ext)
		newPath := dir + "/" + newName
		checkCmd := fmt.Sprintf(`(test -e %[1]s || test -L %[1]s) && echo exists || echo notexists`, quoteRemotePath(newPath))
		result, err := client.Execute(checkCmd, 5*time.Second)
		if err != nil {
			return "", err
		}
		if result.Error != "" {
			return "", fmt.Errorf("check remote filename: %s", result.Error)
		}
		if strings.TrimSpace(result.Output) == "notexists" {
			return newPath, nil
		}
	}

	return path, fmt.Errorf("cannot find unique filename")
}

func (s *FileService) DownloadFile(server *model.Server, remotePath string) ([]byte, error) {
	remotePath = strings.ReplaceAll(remotePath, "\\", "/")
	if !strings.HasPrefix(remotePath, "/") {
		remotePath = "/" + remotePath
	}

	cmd := fmt.Sprintf(`base64 -- %s`, quoteRemotePath(remotePath))
	output, err := SSHSvc.ExecuteCommand(server, cmd, 30*time.Second)
	if err != nil {
		return nil, err
	}

	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(output))
	if err != nil {
		return nil, fmt.Errorf("decode base64 error: %v", err)
	}
	return data, nil
}

func (s *FileService) GetFileStat(server *model.Server, remotePath string) (*FileInfo, error) {
	cmd := fmt.Sprintf(`stat -c "%%s %%Y %%a" -- %s`, quoteRemotePath(remotePath))
	output, err := SSHSvc.ExecuteCommand(server, cmd, 5*time.Second)
	if err != nil {
		return nil, err
	}

	fields := strings.Fields(strings.TrimSpace(output))
	if len(fields) < 3 {
		return nil, fmt.Errorf("invalid stat output")
	}

	return &FileInfo{
		Path:    remotePath,
		Name:    path.Base(remotePath),
		Size:    parseInt64(fields[0]),
		Mode:    fields[2],
		ModTime: time.Unix(parseInt64(fields[1]), 0),
	}, nil
}

func (s *FileService) SearchFiles(server *model.Server, path, pattern string) ([]string, error) {
	cmd := fmt.Sprintf(`find %s -name %s 2>/dev/null`, quoteRemotePath(path), quoteRemotePath(pattern))
	output, err := SSHSvc.ExecuteCommand(server, cmd, 30*time.Second)
	if err != nil {
		return nil, err
	}

	if output == "" {
		return []string{}, nil
	}
	return strings.Split(strings.TrimSuffix(output, "\n"), "\n"), nil
}
