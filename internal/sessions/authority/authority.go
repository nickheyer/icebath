// Package authority is the contract that decides who may act on a session right now: the inputs queued for it, the sessions reserved
// for a sender, the leases and claims on it, and the epochs for the processes that run it. It holds the vocabulary every backend and
// every caller shares byte for byte: the admission ledger limits and outcomes, the canonical JSON and the fingerprint behind each
// exact-retry check, the fence counters a write carries, the principals that send inputs and the owner rule data. Stores implement the
// repository interfaces in this package, and their refusals are errors from package fault.
package authority
