package aprond

// SetTestDefaults sets defaults, for defaults_test.go.
func SetTestDefaults(set func() Set) { defaults = set }
