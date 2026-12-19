package audit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	DefaultMaxBytes = 10 * 1024 * 1024
	DefaultMaxFiles = 5
)

type Logger struct {
	mu       sync.Mutex
	path     string
	file     *os.File
	size     int64
	maxBytes int64
	maxFiles int
}

type RequestRecord struct {
	Type           string   `json:"type"`
	Time           string   `json:"time"`
	ID             string   `json:"id"`
	NodeName       string   `json:"node_name"`
	NodeTags       []string `json:"node_tags"`
	RemoteIP       string   `json:"remote_ip"`
	KeyFingerprint string   `json:"key_fingerprint"`
	KeyComment     string   `json:"key_comment"`
	Target         string   `json:"target"`
	Cwd            string   `json:"cwd"`
	Kind           string   `json:"kind"`
	Command        string   `json:"command"`
	// File command fields. The content itself is never logged; its
	// hash and size are enough to identify what was approved.
	Path           string `json:"path,omitempty"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
	ContentSHA256  string `json:"content_sha256,omitempty"`
	ContentBytes   int    `json:"content_bytes,omitempty"`
	PatchSHA256    string `json:"patch_sha256,omitempty"`
	PatchBytes     int    `json:"patch_bytes,omitempty"`
	Mode           string `json:"mode,omitempty"`
	Explanation    string `json:"explanation"`
	TimeoutSec     int    `json:"timeout_sec"`
	Digest         string `json:"digest"`
}

type DecisionRecord struct {
	Type     string `json:"type"`
	Time     string `json:"time"`
	ID       string `json:"id"`
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
	Question string `json:"question,omitempty"`
}

type InterruptRecord struct {
	Type   string `json:"type"`
	Time   string `json:"time"`
	ID     string `json:"id"`
	Signal string `json:"signal"`
	Result string `json:"result"`
}

type ExecutionRecord struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time"`
	ExitCode  *int   `json:"exit_code,omitempty"`
	TimedOut  bool   `json:"timed_out"`
	Error     string `json:"error,omitempty"`
}

func Open(path string) (*Logger, error) {
	return OpenWithLimits(path, DefaultMaxBytes, DefaultMaxFiles)
}

func OpenWithLimits(path string, maxBytes int64, maxFiles int) (*Logger, error) {
	if maxBytes <= 0 || maxFiles < 0 {
		return nil, fmt.Errorf("invalid audit log limits")
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &Logger{
		path:     path,
		file:     f,
		size:     info.Size(),
		maxBytes: maxBytes,
		maxFiles: maxFiles,
	}, nil
}

func (l *Logger) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

// Log writes one JSON record as a line.
func (l *Logger) Log(v any) error {
	if l == nil {
		return nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return fmt.Errorf("audit log is closed")
	}
	if l.size > 0 && l.size+int64(len(data)) > l.maxBytes {
		if err := l.rotateLocked(); err != nil {
			return err
		}
	}
	n, err := l.file.Write(data)
	l.size += int64(n)
	return err
}

func (l *Logger) rotateLocked() error {
	if err := l.file.Close(); err != nil {
		return err
	}
	if l.maxFiles > 0 {
		_ = os.Remove(l.path + "." + fmt.Sprint(l.maxFiles))
		for i := l.maxFiles - 1; i >= 1; i-- {
			from := l.path + "." + fmt.Sprint(i)
			to := l.path + "." + fmt.Sprint(i+1)
			if err := os.Rename(from, to); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		if err := os.Rename(l.path, l.path+".1"); err != nil && !os.IsNotExist(err) {
			return err
		}
	} else {
		if err := os.Remove(l.path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	l.file = f
	l.size = 0
	return nil
}

func TimeString(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}
