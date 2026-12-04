package downloader

import (
	"slices"
	"strings"
)

// Performer is one entry of a track's "performers" string: someone credited
// on the track, and what for.
type Performer struct {
	Name  string
	Roles []string
}

// isMainArtist reports whether one of the roles is Qobuz's main artist. Labels
// deliver it both as "MainArtist" and as "Main Artist".
func (p Performer) isMainArtist() bool {
	return slices.ContainsFunc(p.Roles, func(role string) bool {
		return strings.EqualFold(strings.ReplaceAll(role, " ", ""), "MainArtist")
	})
}

// parsePerformers reads a track's "performers" string, which Qobuz sends as
//
//	Name, Role, Role - Name, Role - Name
//
// The layout is free text and not escaped: people are separated by " - " and
// a name from its roles by ",", and a name can hold a comma of its own
// ("Tyler, The Creator, MainArtist"). Nothing in the string says where such
// a name ends, so names is every name the structured fields give for the
// track and its album: an entry that begins with one of them has that name.
// Any other entry's name ends at its first comma, which cuts a name with a
// comma that the structured fields spell differently.
//
// Names and roles are otherwise kept as written, minus the whitespace around
// them (some labels end every entry with a carriage return).
func parsePerformers(s string, names []string) []Performer {
	var out []Performer
	for _, entry := range strings.Split(s, " - ") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		name, rest, _ := strings.Cut(entry, ",")
		for _, known := range names {
			if len(known) > len(name) && (entry == known || strings.HasPrefix(entry, known+",")) {
				name, rest = known, entry[len(known):]
			}
		}
		p := Performer{Name: strings.TrimSpace(name)}
		for _, role := range strings.Split(rest, ",") {
			if role = strings.TrimSpace(role); role != "" {
				p.Roles = append(p.Roles, role)
			}
		}
		out = append(out, p)
	}
	return out
}

// creditsText is a track's "performers" string as it is written to the file:
// what Qobuz sent, without the carriage returns some labels end every entry
// with ("Piano\r - Johann Sebastian Bach, Composer\r"). They mean nothing
// there, and one printed to a terminal sends the cursor back to the start of
// the line, so the rest of the credits overwrote the line they were on.
func creditsText(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "\r", ""))
}

// trackArtists returns the values of ARTIST: the name of every performer of
// the track credited as a main artist, in the order Qobuz lists them. A
// track that credits none gets track.performer, which is a single name (the
// first main artist only), and failing that the album's artist.
func trackArtists(track, album map[string]interface{}) []string {
	performer := nestedStr(track, "performer", "name")
	known := []string{performer, nestedStr(album, "artist", "name")}
	list, _ := album["artists"].([]interface{})
	for _, e := range list {
		artist, _ := e.(map[string]interface{})
		known = append(known, nestedStr(artist, "name"))
	}

	var names []string
	for _, p := range parsePerformers(nestedStr(track, "performers"), known) {
		if p.isMainArtist() && p.Name != "" && !slices.Contains(names, p.Name) {
			names = append(names, p.Name)
		}
	}
	switch {
	case len(names) > 0:
		return names
	case performer != "":
		return []string{performer}
	}
	return []string{nestedStr(album, "artist", "name")}
}
