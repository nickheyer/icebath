package server

// The kind of the webhooks services such as GitHub post signed events to, at the address of each on the listener of this computer
type posted struct{}

func (posted) Kinds() []Kind {
	return []Kind{{Name: Signed, Title: "Signed events", Posted: true,
		About: "Events a service such as GitHub posts to the address of the webhook, signed with its secret"}}
}
