// Package player is amcore-go's shared UI-agnostic playback core.
//
// It progressively downloads and decodes ALAC and AAC streams,
// keeps them in a bounded disk cache when asked, opens one track ahead, and
// drives the system output through package audio. Use [New] for a managed
// song queue with an amsdk session, or [NewEngine] for application-owned
// scheduling, local files and custom sources.
// Both MP4 playback and live radio use MyGo's AAC backend, which determines
// HE-AAC and HE-AAC v2 availability.
package player
