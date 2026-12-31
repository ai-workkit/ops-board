package blockreport

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
	"time"
)

const (
	maxBlocklist = 4 << 20      // bot-guard의 상한과 같다
	maxUnix      = 253402300799 // 9999-12-31T23:59:59Z. 넘으면 RFC 3339로 적지 못한다
)

// ErrBadBlocklist는 형식이 맞지 않는 차단 목록 파일이다.
var ErrBadBlocklist = errors.New("blockreport: 쓸 수 없는 차단 목록 파일")

// LoadBlocklist는 bot-guard가 관리하는 게이트웨이의 차단 목록 파일을 읽는다.
func LoadBlocklist(r io.Reader) ([]Rule, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBlocklist+1))
	if err != nil {
		return nil, fmt.Errorf("blockreport: 차단 목록 파일 읽기: %w", err)
	}
	if len(data) > maxBlocklist {
		return nil, fmt.Errorf("%w: %d바이트를 넘음", ErrBadBlocklist, maxBlocklist)
	}
	out, err := parseBlocklist(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadBlocklist, err)
	}
	return out, nil
}

func parseBlocklist(data []byte) ([]Rule, error) {
	m, err := object(data, "version", "entries")
	if err != nil {
		return nil, err
	}
	version, err := value[int](m, "version")
	if err != nil {
		return nil, err
	}
	if version != 1 {
		return nil, fmt.Errorf("version %d", version)
	}
	return list(m, "entries", parseEntry)
}

func parseEntry(data []byte) (r Rule, err error) {
	m, err := object(data, "cidr", "expires_at", "proposal_id")
	if err != nil {
		return r, err
	}
	cidr, err := value[string](m, "cidr")
	if err != nil {
		return r, err
	}
	if r.CIDR, err = netip.ParsePrefix(cidr); err != nil || r.CIDR != r.CIDR.Masked() {
		return r, errors.New("cidr이 표준 표기의 대역이 아님")
	}
	expires, err := value[int64](m, "expires_at")
	if err != nil {
		return r, err
	}
	if expires <= 0 || expires > maxUnix {
		return r, errors.New("expires_at이 범위 밖")
	}
	at := time.Unix(expires, 0).UTC()
	r.ExpiresAt = &at
	_, err = value[string](m, "proposal_id")
	return r, err
}
