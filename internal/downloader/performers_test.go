package downloader

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The strings are ones Qobuz sent (2026-12-04), shortened.
func TestParsePerformers(t *testing.T) {
	tests := []struct {
		name  string
		in    string
		names []string
		want  []Performer
	}{
		{"people and their roles",
			"Jay-Z, MainArtist - Kanye West, MainArtist, Producer, ComposerLyricist - Frank Ocean, FeaturedArtist", nil,
			[]Performer{
				{"Jay-Z", []string{"MainArtist"}},
				{"Kanye West", []string{"MainArtist", "Producer", "ComposerLyricist"}},
				{"Frank Ocean", []string{"FeaturedArtist"}},
			}},
		{"a role of several words, and one that repeats",
			"Simon & Garfunkel, Associated Performer, Main Artist, Associated Performer - Joe Osborn, Bass", nil,
			[]Performer{
				{"Simon & Garfunkel", []string{"Associated Performer", "Main Artist", "Associated Performer"}},
				{"Joe Osborn", []string{"Bass"}},
			}},
		{"carriage returns and spaces around an entry",
			"Nas, Co-Producer, Main Artist\r - L.E.S., Producer\r - A.Z.\r - The Bloody Beetroots , MainArtist", nil,
			[]Performer{
				{"Nas", []string{"Co-Producer", "Main Artist"}},
				{"L.E.S.", []string{"Producer"}},
				{"A.Z.", nil},
				{"The Bloody Beetroots", []string{"MainArtist"}},
			}},
		{"a hyphen inside a name is not a separator",
			"The-Dream, FeaturedArtist - Boi-1da, Producer - Hans-Rudolf Müller, RecordingEngineer", nil,
			[]Performer{
				{"The-Dream", []string{"FeaturedArtist"}},
				{"Boi-1da", []string{"Producer"}},
				{"Hans-Rudolf Müller", []string{"RecordingEngineer"}},
			}},
		{"a known name keeps its comma",
			"Tyler Okonma, Composer - Tyler, The Creator, Producer, MainArtist - Tyler, The Creator feat. YG, AssociatedPerformer",
			[]string{"Tyler, The Creator", "Tyler", ""},
			[]Performer{
				{"Tyler Okonma", []string{"Composer"}},
				{"Tyler, The Creator", []string{"Producer", "MainArtist"}},
				{"Tyler", []string{"The Creator feat. YG", "AssociatedPerformer"}},
			}},
		{"a known name that is the whole entry",
			"Emerson, Lake & Palmer\r", []string{"Emerson, Lake & Palmer"},
			[]Performer{{"Emerson, Lake & Palmer", nil}}},
		{"a known name is not matched inside a longer one",
			"Tylerson, Vocals", []string{"Tyler"},
			[]Performer{{"Tylerson", []string{"Vocals"}}}},
		{"an unknown name ends at its first comma",
			"Peter, Paul & Mary, MainArtist", []string{"Peter, Paul and Mary"},
			[]Performer{{"Peter", []string{"Paul & Mary", "MainArtist"}}}},
		{"nothing", "", nil, nil},
		{"only separators", " -  - ", nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parsePerformers(tt.in, tt.names); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parsePerformers(%q)\n got %q\nwant %q", tt.in, got, tt.want)
			}
		})
	}
}

// ARTIST is every main artist of the track's credits; track.performer, a
// single name, only stands in when the credits name none.
func TestBuildFLACTags_Artists(t *testing.T) {
	named := func(name string) map[string]interface{} { return map[string]interface{}{"name": name} }
	album := map[string]interface{}{
		"artist":  named("Album Artist"),
		"artists": []interface{}{named("Earth, Wind & Fire")},
	}
	tests := []struct {
		name  string
		track map[string]interface{}
		want  []string
	}{
		{"every main artist, in the order of the credits",
			map[string]interface{}{"performer": named("Travis Scott"),
				"performers": "Mike Dean, MixingEngineer - The Weeknd, MainArtist, AssociatedPerformer - Travis Scott, MainArtist"},
			[]string{"The Weeknd", "Travis Scott"}},
		{"both spellings of the role, featured artists left out",
			map[string]interface{}{"performer": named("João Gilberto"),
				"performers": "João Gilberto, Main Artist - Stan Getz, mainartist - Astrud Gilberto, FeaturedArtist"},
			[]string{"João Gilberto", "Stan Getz"}},
		{"the name is the credits' spelling, not the performer's",
			map[string]interface{}{"performer": named("Jay Z"), "performers": "Jay-Z, MainArtist"},
			[]string{"Jay-Z"}},
		{"a comma in the performer's name",
			map[string]interface{}{"performer": named("Tyler, The Creator"),
				"performers": "Tyler, The Creator, MainArtist, Producer"},
			[]string{"Tyler, The Creator"}},
		{"a comma in a name of album.artists",
			map[string]interface{}{"performer": named("Maurice White"),
				"performers": "Earth, Wind & Fire, Associated Performer, Main Artist"},
			[]string{"Earth, Wind & Fire"}},
		{"a name credited twice is written once",
			map[string]interface{}{"performers": "Nas, MainArtist - L.E.S., Producer - Nas, Main Artist"},
			[]string{"Nas"}},
		{"no main artist in the credits",
			map[string]interface{}{"performer": named("Berliner Philharmoniker"),
				"performers": "Ludwig van Beethoven, Composer - Herbert von Karajan, Conductor"},
			[]string{"Berliner Philharmoniker"}},
		{"no credits", map[string]interface{}{"performer": named("Performer")}, []string{"Performer"}},
		{"neither credits nor performer", map[string]interface{}{}, []string{"Album Artist"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.track["title"] = "x"
			if got := buildFLACTags(tt.track, album, nil, false)["ARTIST"]; !slices.Equal(got, tt.want) {
				t.Errorf("album download: ARTIST = %q, want %q", got, tt.want)
			}
			tt.track["album"] = album
			if got := buildFLACTags(tt.track, nil, nil, true)["ARTIST"]; !slices.Equal(got, tt.want) {
				t.Errorf("lone track: ARTIST = %q, want %q", got, tt.want)
			}
		})
	}
	if got, ok := buildFLACTags(map[string]interface{}{"title": "x"}, nil, nil, false)["ARTIST"]; ok {
		t.Errorf("no name anywhere: ARTIST = %q, want none", got)
	}
}

// Some labels end every entry of the credits with a carriage return. It is
// not written to the file, where it also garbled the dry run's listing.
func TestBuildFLACTags_CreditsWithoutCarriageReturns(t *testing.T) {
	track := map[string]interface{}{
		"title":      "x",
		"performers": "Glenn Gould, Main Artist, Piano\r - Johann Sebastian Bach, Composer\r - Hans-Rudolf Müller, Recording Engineer\r",
	}
	tags := buildFLACTags(track, nil, nil, false)
	want := []string{"Glenn Gould, Main Artist, Piano - Johann Sebastian Bach, Composer - Hans-Rudolf Müller, Recording Engineer"}
	if got := tags["DESCRIPTION"]; !slices.Equal(got, want) {
		t.Errorf("DESCRIPTION = %q, want %q", got, want)
	}
	if got := tags["ARTIST"]; !slices.Equal(got, []string{"Glenn Gould"}) {
		t.Errorf("ARTIST = %q, want Glenn Gould", got)
	}
	for _, line := range tags.lines() {
		if strings.ContainsAny(line, "\r\n") {
			t.Errorf("tag holds a line break: %q", line)
		}
	}
}
