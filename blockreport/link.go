package blockreport

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// ContentSHA256은 차단 제안의 대상과 이유의 해시다. 온톨로지는 제안에 새 ID를 붙이지만 두 값은 그대로 두므로,
// 제안 문서와 bot-approval의 제출 기록이 같은 제안인지 이 값으로 가른다.
func ContentSHA256(cidr, reason string) string {
	data, err := json.Marshal([]string{cidr, reason})
	if err != nil {
		panic(fmt.Sprintf("blockreport: 문자열 배열의 직렬화: %v", err)) // 문자열은 실패하지 않는다
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// unrecorded는 기록 파일에 없는 제안과, 어느 기록이 제 것인지 몰라 있는지 없는지 가르지 못한 제안의 ID다.
func unrecorded(in Input) (missing, unknown []string) {
	missing = []string{}
	ids := map[string]bool{}
	free := map[string]int{} // 해시마다 짝을 찾지 못한 기록 수
	left, unhashed := 0, 0   // 짝을 찾지 못한 기록과 그 가운데 해시가 없는 것
	for _, p := range in.Records.Proposals {
		ids[p.ID] = true
		if !ontologyID.MatchString(p.ID) {
			continue
		}
		left++
		if p.ContentSHA256 == "" {
			unhashed++
			continue
		}
		free[p.ContentSHA256]++
	}
	var rest []string
	for _, p := range in.Proposed {
		content, ok := in.Contents[p.ID]
		switch {
		case ids[p.ID]:
		case ok && free[content] > 0:
			free[content]--
			left--
		default:
			rest = append(rest, p.ID)
		}
	}
	for _, id := range rest {
		_, ok := in.Contents[id]
		if left == 0 || ok && unhashed == 0 {
			missing = append(missing, id)
		} else {
			unknown = append(unknown, id)
		}
	}
	return missing, unknown
}
