package config

// Settings of the sign-in proxy, kept per profile because each profile signs in to its own provider accounts.
const (
	Key = "signin_proxy"
	// Enabled runs the proxy for the profile while icebath runs.
	Enabled = Key + ".enabled"
	// Upstream names the provider sign-in that forwarded requests carry, or Automatic.
	Upstream = Key + ".upstream"
	// Address is the local address and port the proxy listens on.
	Address = Key + ".address"
)

// Automatic picks the first upstream with a ready sign-in.
const Automatic = "auto"

// DefaultAddress is the loopback address the proxy listens on unless another is set.
const DefaultAddress = "127.0.0.1:8653"

// Name is the background service and slash command name of the sign-in proxy.
const Name = "signin-proxy"

// Folder is the profile folder that holds the proxy's listener lock.
const Folder = "signin-proxy"

// KeyVariable is the profile credential variable holding the access key required on non-loopback proxy binds.
const KeyVariable = "ICEBATH_SIGNIN_PROXY_KEY"

// Notice says who is answerable for the traffic the proxy forwards.
const Notice = "Your providers' terms govern whether a subscription may be used by other apps. You are responsible for all proxy traffic."
