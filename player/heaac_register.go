//go:build !noheaac

package player

import "github.com/SyngUp/amcore-hiro-go/player/heaac" // HE-AAC in MP4

var newRadioCodec = heaac.NewCodec
