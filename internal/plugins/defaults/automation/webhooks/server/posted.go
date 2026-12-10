package server

// posted implements the default signed-HTTP webhook kind.
type posted struct{}

func (posted) Kinds() []Kind {
	return []Kind{{Name: Signed, Title: "Signed events", Posted: true,
		About: "Signed HTTP events posted by services such as GitHub"}}
}
