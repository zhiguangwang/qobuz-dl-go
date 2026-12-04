package downloader

import (
	"context"
	"fmt"
	"sync"
)

// genreCache remembers the name of every genre looked up in this run, by id.
// The genre tree is small and albums share its upper levels, so after the
// first album of a genre nothing is asked again. A lookup that failed is
// remembered too, as "": a genre the API will not name is asked for once, not
// once per album.
type genreCache struct {
	mu    sync.Mutex
	names map[string]string
}

// resolveGenres names every level of the album's genre, from the broadest to
// the album's own: the values of its GENRE tag, in the order they are
// written. It returns nil for an album Qobuz files under no genre.
//
// Qobuz files an album under one genre and sends that genre's ancestry as
// ids, root first (genre.path); a name comes from genre/get, in the language
// of the account. genres_list holds the same levels as text, but always in
// French, and not always of the same tree. The album's own genre arrives
// named, so only its ancestors are asked for.
//
// It is called when the metadata arrives, before anything is downloaded, and
// the names travel with the album's metadata to buildFLACTags: the tags are
// complete before the first track starts. A level that cannot be named is
// not guessed at: the album keeps the one name it came with.
func (d *Downloader) resolveGenres(ctx context.Context, album map[string]interface{}) []string {
	genre, _ := album["genre"].(map[string]interface{})
	if genre == nil {
		return nil
	}
	own, _ := genre["name"].(string)
	ownID := idStr(genre["id"])
	if own != "" && genre["id"] != nil {
		d.genres.remember(ownID, own)
	}

	var ids []string
	path, _ := genre["path"].([]interface{})
	for _, id := range path {
		ids = append(ids, idStr(id))
	}
	if len(ids) == 0 && genre["id"] != nil {
		ids = []string{ownID}
	}

	names := make([]string, 0, len(ids))
	for _, id := range ids {
		name := d.genreName(ctx, id)
		if name == "" {
			if own == "" {
				return nil
			}
			return []string{own}
		}
		names = append(names, name)
	}
	return names
}

// genreName returns the name of a genre, asking the API the first time an id
// is seen. "" means it could not be found out.
func (d *Downloader) genreName(ctx context.Context, id string) string {
	// Held across the request: two albums asking for the same genre at once
	// would both miss, and both ask.
	d.genres.mu.Lock()
	defer d.genres.mu.Unlock()
	if name, ok := d.genres.names[id]; ok {
		return name
	}
	meta, err := d.Client.GetGenre(ctx, id)
	if ctx.Err() != nil {
		return "" // stopped, not failed: nothing to remember or to report
	}
	name, _ := meta["name"].(string)
	if err == nil && name == "" {
		err = fmt.Errorf("the answer has no name")
	}
	if err != nil {
		fmt.Fprintf(d.termOut(), "\033[33mGenre %s could not be looked up, so GENRE will hold only the album's own genre: %v\033[0m\n", id, err)
	}
	if d.genres.names == nil {
		d.genres.names = map[string]string{}
	}
	d.genres.names[id] = name
	return name
}

// remember records a name that arrived without being asked for.
func (c *genreCache) remember(id, name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.names == nil {
		c.names = map[string]string{}
	}
	if c.names[id] == "" {
		c.names[id] = name
	}
}
