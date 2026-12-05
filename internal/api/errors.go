package api

import "fmt"

type AuthenticationError struct{ msg string }
type IneligibleError struct{ msg string }
type InvalidAppIDError struct{ msg string }
type InvalidAppSecretError struct{ msg string }
type InvalidQualityError struct{ msg string }

// BlockedError is Qobuz refusing the account itself: error_code USER_BLOCKED,
// on any endpoint. The credentials are fine and nothing here can lift it, so
// its text names the one way out and never sends the user to log in again.
type BlockedError struct{}

func (e *BlockedError) Error() string {
	return "Qobuz has blocked this account (USER_BLOCKED): only Qobuz support can lift it, logging in again will not help"
}

func (e *AuthenticationError) Error() string   { return fmt.Sprintf("authentication error: %s", e.msg) }
func (e *IneligibleError) Error() string       { return fmt.Sprintf("ineligible: %s", e.msg) }
func (e *InvalidAppIDError) Error() string     { return fmt.Sprintf("invalid app id: %s", e.msg) }
func (e *InvalidAppSecretError) Error() string { return fmt.Sprintf("invalid app secret: %s", e.msg) }
func (e *InvalidQualityError) Error() string   { return fmt.Sprintf("invalid quality: %s", e.msg) }
