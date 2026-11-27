package local

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/digitalwayhk/core/pkg/utils"

	"github.com/zeromicro/go-zero/core/logx"
)

func GetDbPath(path string) (string, error) {
	raw := strings.TrimSpace(path)
	if raw == "" || filepath.IsAbs(raw) || strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "\\") {
		return "", errors.New("invalid db path")
	}
	slash := filepath.ToSlash(raw)
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return "", errors.New("invalid db path")
		}
	}
	slash = strings.TrimPrefix(slash, "./")
	slash = strings.TrimSuffix(slash, "/")
	cleaned := filepath.Clean(filepath.FromSlash(slash))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) || filepath.IsAbs(cleaned) {
		return "", errors.New("invalid db path")
	}
	cleanSlash := filepath.ToSlash(cleaned)
	if !strings.HasPrefix(cleanSlash, "db") {
		if !strings.Contains(cleanSlash, "/") {
			path = filepath.Join("db", cleanSlash, cleanSlash)
		} else {
			path = filepath.Join("db", cleaned)
		}
	} else {
		path = cleaned
	}

	basePath := utils.Getpath()
	if basePath == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", errors.New("get working dir error:" + err.Error())
		}
		basePath = cwd
	}

	dns := filepath.Join(basePath, path)
	rel, err := filepath.Rel(basePath, dns)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("invalid db path")
	}
	if err := os.MkdirAll(filepath.Dir(dns), 0o750); err != nil {
		return "", errors.New("create db dir error:" + err.Error())
	}
	return dns, nil
}
func GetDbFileInfo(file string) (time.Time, int64) {
	fi, err := os.Stat(file)
	if err != nil || fi == nil {
		logx.Error("get db file info error:", file, err)
		return time.Time{}, 0
	}
	return fi.ModTime(), fi.Size()
}
