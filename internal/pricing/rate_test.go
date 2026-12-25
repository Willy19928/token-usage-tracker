package pricing

import (
	"strings"
	"testing"
)

func TestParseUSDPerMillionSaysWhatIsWrong(t *testing.T) {
	for value, want := range map[string]string{
		"":                      "非負十進位",
		"abc":                   "非負十進位",
		"-1":                    "非負十進位",
		"1.x":                   "非負十進位",
		"1.":                    "非負十進位",
		"1.abcd":                "非負十進位",
		"1.2345":                "三位小數",
		"1000000.5":             "超出範圍",
		"1000001":               "超出範圍",
		"99999999999999999999":  "超出範圍",
		"9999999999999999999.5": "超出範圍",
	} {
		if _, err := parseUSDPerMillion(value); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %s", value, err, want)
		}
	}
	if nano, err := parseUSDPerMillion("0.075"); err != nil || nano != 75 {
		t.Errorf("0.075 = %d, %v", nano, err)
	}
}
