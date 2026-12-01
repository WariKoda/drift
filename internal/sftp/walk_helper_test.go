package sftp

import "github.com/WariKoda/drift/internal/fs"

// walkFiles calls fn for every regular file below root, descending into every
// directory Walk offers.
func walkFiles(c *Client, root string, fn func(string) error) error {
	return walkFilesWithActivity(c, root, fn, nil)
}

func walkFilesWithActivity(c *Client, root string, fn func(string) error, activity func() error) error {
	return c.Walk(root, func(level []fs.Listing) ([]string, error) {
		var next []string
		for _, listing := range level {
			for _, entry := range listing.Entries {
				switch {
				case entry.Kind == fs.EntryDir:
					next = append(next, entry.Path)
				case entry.Kind == fs.EntryFile && entry.Mode.IsRegular():
					if err := fn(entry.Path); err != nil {
						return nil, err
					}
				}
			}
		}
		return next, nil
	}, activity)
}
