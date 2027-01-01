package export

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	filePrefix      = "endpoint-window.v1."
	callsFilePrefix = "endpoint-calls.v1."
	fileSuffix      = ".jsonl"
	fileStamp       = "20060102T150405Z"
)

// FileName은 내보내기 파일 이름이다. to는 정시다.
func FileName(to time.Time) string { return fileName(filePrefix, to) }

// CallsFileName은 호출 내보내기 파일 이름이다. to는 정시다.
func CallsFileName(to time.Time) string { return fileName(callsFilePrefix, to) }

func fileName(prefix string, to time.Time) string {
	return prefix + to.UTC().Format(fileStamp) + fileSuffix
}

// PruneFiles는 FileName이나 CallsFileName 형식이고 to가 before보다 이른 파일을 지운다. keep은 지우지 않는 파일 이름이다.
func PruneFiles(dir string, before time.Time, keep ...string) (removed int, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, fmt.Errorf("export: 정리할 디렉터리 읽기: %w", err)
	}
	for _, e := range entries {
		to, ok := fileTime(e.Name())
		if !ok || !e.Type().IsRegular() || slices.Contains(keep, e.Name()) || !to.Before(before) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			return removed, fmt.Errorf("export: 옛 파일 지우기: %w", err)
		}
		removed++
	}
	return removed, nil
}

// fileTime은 두 내보내기의 이름에서만 to를 돌려준다.
func fileTime(name string) (time.Time, bool) {
	for _, prefix := range []string{filePrefix, callsFilePrefix} {
		s, ok := strings.CutPrefix(name, prefix)
		if !ok {
			continue
		}
		to, err := time.Parse(fileStamp, strings.TrimSuffix(s, fileSuffix))
		// time.Parse는 소수 초도 받으므로 다시 만든 이름과 대조한다.
		if err == nil && fileName(prefix, to) == name && to.Equal(to.Truncate(time.Hour)) {
			return to, true
		}
	}
	return time.Time{}, false
}
