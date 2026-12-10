// Package authority defines the session ownership, admission ledger, binding, lease, and epoch contracts shared by stores and callers.
// Stores implement the repository interfaces in this package and return refusals using package fault errors.
package authority
