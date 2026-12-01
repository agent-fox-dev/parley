package number_test

import (
	"testing"

	"github.com/agent-fox-dev/parley/internal/forge/number"
)

func TestParse_AcceptsOnlyAPositiveDecimalInt32(t *testing.T) {
	t.Parallel()
	for s, want := range map[string]int64{"1": 1, "42": 42, "2147483647": 2147483647} {
		if n, err := number.Parse(s); n != want || err != nil {
			t.Errorf("Parse(%q) = %d, %v, want %d", s, n, err, want)
		}
	}
	for _, s := range []string{"", "0", "01", "+1", "-1", "1.0", "1e3", "abc", " ", "2147483648", "99999999999999999999", "١"} {
		if n, err := number.Parse(s); err == nil || err.Error() != number.Message {
			t.Errorf("Parse(%q) = %d, %v, want the error %q", s, n, err, number.Message)
		}
	}
}
