package service

import "testing"

func TestParseLsLinePreservesRemoteNames(t *testing.T) {
	tests := []struct {
		line string
		name string
		size int64
	}{
		{"-rw-r--r-- 1 user group 42 Jan  2 09:00  report  final.txt ", " report  final.txt ", 42},
		{"lrwxrwxrwx 1 user group 12 Jan  2 09:00 shared dir -> /srv/shared files", "shared dir", 0},
	}
	for _, tt := range tests {
		info := parseLsLine(tt.line, "/data")
		if info == nil || info.Name != tt.name || info.Path != "/data/"+tt.name || info.Size != tt.size {
			t.Errorf("parseLsLine(%q) = %+v", tt.line, info)
		}
	}
}
