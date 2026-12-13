package browse

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSearchFlatMappedProjection(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("types") != "songs,albums" || q.Get("platform") != "web" || q.Get("format[resources]") != "map" ||
			q.Get("extend") != "artistUrl,inLibrary" || q.Get("l") != "ja-JP" || q.Get("offset") != "25" ||
			q.Has("with") || r.Header.Get("Media-User-Token") != "mut" {
			t.Errorf("unexpected mapped search: %s", r.URL)
		}
		io.WriteString(w, `{
			"results":{
				"albums":{"next":"/more?offset=20","data":[{"type":"albums","id":"unresolved"}]},
				"songs":{"next":"/more?cursor=x","data":[
					{"type":"songs","id":"2"},{"type":"songs","id":"1"},{"type":"songs","id":"3"}
				]}
			},
			"resources":{"songs":{
				"1":{"type":"songs","id":"1","attributes":{"name":"Out","inLibrary":false}},
				"2":{"type":"songs","id":"2","attributes":{"name":"In","inLibrary":true}},
				"3":{"type":"songs","id":"3","attributes":{"name":"Unknown"}}
			}}
		}`)
	}))
	defer srv.Close()
	result, err := newTestBrowseClient(t, srv.URL).Search(t.Context(), "jp", "song", SearchOptions{
		Types: []string{"songs", "albums"}, Offset: 25, Language: "ja-JP", MediaUserToken: "mut",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Groups) != 1 || len(result.NextOffset) != 1 || result.NextOffset["songs"] != 50 {
		t.Fatalf("expected only the visible group and its offset, got %+v", result)
	}
	g := result.Groups[0]
	if g.Style != ShelfTracks || g.NextOffset != 50 || g.Next != "/more?cursor=x" || len(g.Items) != 3 ||
		g.Items[0].Title != "In" || !g.Items[0].InLibrary || g.Items[1].InLibrary || g.Items[2].InLibrary {
		t.Fatalf("unexpected projection: %+v", g)
	}
	if marks := result.InLibrary["songs"]; len(marks) != 1 || !marks["2"] {
		t.Fatalf("browse must retain only positive marks, got %v", marks)
	}
}
