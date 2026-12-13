package amsdk_test

import (
	"context"
	"fmt"
	"log"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/ampapi/library"
	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/download"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

// Catalog browsing needs a storefront but no signed-in account or player.
func ExampleNewData() {
	data := amsdk.NewData(amsdk.DataConfig{Scope: playback.Scope{Storefront: "jp"}})
	songs, err := data.SearchSongs(context.Background(), "MyGO!!!!!")
	if err != nil {
		log.Print(playback.Diagnose(err))
		return
	}
	for _, song := range songs {
		fmt.Println(song.Title, song.ArtistName)
	}
}

// Use an existing sign-in and inspect the selected rendition without exposing
// the stream URL or its authorization headers.
func ExampleOpen() {
	client, err := amsdk.Open(amsdk.Config{StateDir: "./accounts", CacheDir: "./cache"})
	if err != nil {
		log.Print(playback.Diagnose(err))
		return
	}
	defer client.Close()

	ctx := amcore.WithAccount(context.Background(), "my-account-id")
	stream, err := client.Resolve(ctx, playback.Request{
		ID: "123456789", Quality: "hires",
		Policy: playback.QualityPolicy{MaxSampleRate: 96000, MaxBitDepth: 24},
	})
	if err != nil {
		log.Print(playback.Diagnose(err))
		return
	}
	fmt.Println(stream.Selection())
}

func ExampleClient_Download() {
	client, err := amsdk.Open(amsdk.Config{StateDir: "./accounts"})
	if err != nil {
		log.Print(playback.Diagnose(err))
		return
	}
	defer client.Close()
	req := playback.Request{ID: "123456789", Quality: "lossless", Policy: playback.QualityPolicy{Mode: playback.Strict}}
	result, err := client.Download(context.Background(), req, download.File{Path: "audio/song.m4a"})
	if err != nil {
		log.Print(playback.Diagnose(err))
		return
	}
	fmt.Println(result.Bytes, result.Selection)
}

func ExampleClient_SyncLibrary() {
	client, err := amsdk.Open(amsdk.Config{StateDir: "./accounts"})
	if err != nil {
		log.Print(playback.Diagnose(err))
		return
	}
	defer client.Close()
	ctx := context.Background()
	opts := library.SyncOptions{Kind: library.KindSongs}
	first, err := client.SyncLibrary(ctx, opts, library.Snapshot{})
	if err != nil {
		log.Print(playback.Diagnose(err))
		return
	}
	// On the next pass, load the snapshot saved with the previous batch.
	opts.RecentOnly = true
	delta, err := client.SyncLibrary(ctx, opts, first.Next)
	if err != nil {
		log.Print(playback.Diagnose(err))
		return
	}
	fmt.Println(len(delta.Added), len(delta.Updated), len(delta.Removed), delta.Full)
	// Apply the delta and save delta.Next in one application transaction.
}
