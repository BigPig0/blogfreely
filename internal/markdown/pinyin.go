package markdown

import (
	"github.com/mozillazg/go-pinyin"
)

func pinyinOf(r rune) []string {
	args := pinyin.NewArgs()
	args.Style = pinyin.Normal
	args.Heteronym = false
	args.Fallback = func(r rune, args pinyin.Args) []string { return nil }
	parts := pinyin.Pinyin(string(r), args)
	if len(parts) == 0 {
		return nil
	}
	return parts[0]
}
