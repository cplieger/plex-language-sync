package plex

import (
	"encoding/json"
	"encoding/xml"
	"testing"

	"github.com/cplieger/plex-language-sync/internal/streams"
	"github.com/cplieger/plexapi/v4"
)

func FuzzSharedServersXMLUnmarshal(f *testing.F) {
	f.Add([]byte(`<MediaContainer><SharedServer userID="1" username="a" accessToken="t"/></MediaContainer>`))
	f.Add([]byte(`<MediaContainer></MediaContainer>`))
	f.Add([]byte(`not xml`))

	f.Fuzz(func(t *testing.T, data []byte) {
		var v struct {
			SharedServer []SharedServerXML `xml:"SharedServer"`
		}
		_ = xml.Unmarshal(data, &v)
	})
}

func FuzzEpisodeUnmarshal(f *testing.F) {
	f.Add([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"1","index":1,"parentIndex":2}]}}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`not json`))

	f.Fuzz(func(t *testing.T, data []byte) {
		var env plexapi.MC[struct {
			Metadata []streams.Episode `json:"Metadata"`
		}]
		if err := json.Unmarshal(data, &env); err != nil {
			return
		}
		for i := range env.MediaContainer.Metadata {
			_ = env.MediaContainer.Metadata[i].SeasonNum()
			_ = env.MediaContainer.Metadata[i].Num()
			_ = env.MediaContainer.Metadata[i].ShortName()
		}
	})
}
