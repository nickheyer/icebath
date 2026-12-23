package models

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// SearchText returns the lowercase text a model search matches: the model ID with the display name, canonical ID, vendor, repository and
// description its provider or the model catalog lists, so a model is found by any name it is known by. It never changes the ID sent to the
// provider.
func SearchText(facts provider.Facts) string {
	var text strings.Builder
	for _, part := range []string{facts.ID, facts.Title, facts.Canonical, facts.Vendor, facts.Repo, facts.About} {
		if part = strings.TrimSpace(part); part != "" {
			if text.Len() > 0 {
				text.WriteByte(' ')
			}
			text.WriteString(strings.ToLower(part))
		}
	}
	return text.String()
}

// Search returns the rows whose search text or picker note holds every word of query, case-insensitively, in their original order. An
// empty query returns rows unchanged.
func Search(rows []CatalogRow, query string) []CatalogRow {
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 {
		return rows
	}
	var out []CatalogRow
	for _, row := range rows {
		haystack := SearchText(row.Facts) + " " + strings.ToLower(row.Note)
		found := true
		for _, word := range words {
			if !strings.Contains(haystack, word) {
				found = false
				break
			}
		}
		if found {
			out = append(out, row)
		}
	}
	return out
}

// Searched returns c with only the rows matching query, keeping IDs aligned with Rows.
func (c Catalog) Searched(query string) Catalog {
	if strings.TrimSpace(query) == "" {
		return c
	}
	c.Rows = Search(c.Rows, query)
	c.IDs = make([]string, len(c.Rows))
	for i, row := range c.Rows {
		c.IDs[i] = row.Facts.ID
	}
	return c
}
