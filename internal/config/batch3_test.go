package config

import (
	"reflect"
	"testing"
)

// M15：Windows CRLF 配置行尾 \r 必须被剥离，否则 Include glob 匹配失败。
func TestIncludeGlobsStripsCRLF(t *testing.T) {
	cases := []struct {
		line string
		want []string
	}{
		{"Include ~/.ssh/conf.d/*\r", []string{"~/.ssh/conf.d/*"}},
		{"  Include=~/.ssh/extra\r", []string{"~/.ssh/extra"}},
		{"Include a b # comment\r", []string{"a", "b"}},
		{"Include \"~/.ssh/my conf\" # x\r", []string{"~/.ssh/my conf"}},
		{"Host foo\r", nil},
	}
	for _, c := range cases {
		if got := includeGlobs(c.line); !reflect.DeepEqual(got, c.want) {
			t.Errorf("includeGlobs(%q) = %v, want %v", c.line, got, c.want)
		}
	}
}
