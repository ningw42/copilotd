// Package interactions defines the Interactions Shim contract.
package interactions

// Hooks applies to one Interactions HTTP request. Nil callbacks do nothing.
type Hooks struct {
	RewriteRequestModel func(string) (string, bool)
}
