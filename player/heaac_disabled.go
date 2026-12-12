//go:build noheaac

package player

import "github.com/egoist/mygo/audio/aac"

var newRadioCodec = aac.NewCodec
