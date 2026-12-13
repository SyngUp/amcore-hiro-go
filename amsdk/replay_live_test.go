package amsdk_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/ampapi/library"
	"github.com/SyngUp/amcore-hiro-go/amsdk"
)

// Only read a cached token into memory. No manager, device, renewal, account
// writes or playback. Log counts, never identifying data or the raw response.
func TestLiveReplay(t *testing.T) {
	path := os.Getenv("AMSDK_TEST_REPLAY_SESSION")
	if path == "" {
		t.Skip("set AMSDK_TEST_REPLAY_SESSION to a signed-in session file")
	}
	session, err := account.LoadStoreSession(path)
	if err != nil || session.MediaUserToken == "" {
		t.Fatalf("cached user token unavailable: %T", err)
	}
	data := amsdk.NewData(amsdk.DataConfig{MediaUserToken: amsdk.FixedToken(session.MediaUserToken)})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	result, err := data.Replay(ctx)
	var re *ampapi.RequestError
	switch {
	case errors.Is(err, library.ErrReplayUnavailable):
		t.Skip("no eligible annual summary in response")
	case errors.As(err, &re):
		t.Fatalf("Replay: HTTP %d", re.StatusCode)
	case err != nil:
		t.Fatalf("Replay: %T", err)
	}
	count := func(r *ampapi.Relationship) int {
		if r == nil {
			return 0
		}
		return len(r.Data)
	}
	songs, artists, albums := count(result.TopSongs), count(result.TopArtists), count(result.TopAlbums)
	t.Logf("year=%d first page: songs=%d artists=%d albums=%d", result.Year, songs, artists, albums)
	if result.Year == 0 || result.Period != "year" || songs+artists+albums == 0 {
		t.Fatal("incomplete annual summary")
	}
}
