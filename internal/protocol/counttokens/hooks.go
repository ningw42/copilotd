// Package counttokens defines the Count Tokens Shim contract.
package counttokens

// Hooks applies to one Count Tokens HTTP request. Nil callbacks do nothing.
type Hooks struct {
	RewriteRequestModel func(string) (string, bool)
}
