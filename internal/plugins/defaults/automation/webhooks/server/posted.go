package server

// The kind of the webhooks services such as GitHub post signed events to, at the address of each on the listener of this computer
type posted struct{}

func (posted) Kinds() []Kind {
	return []Kind{{Name: Signed, Title: "Signed events", Posted: true,
		About: "Events posted to the webhook's address by a service such as GitHub, signed with its secret"}}
}
