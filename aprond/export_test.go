package aprond

// SetTestDefaults sets the testDefaults, for defaults_test.go.
func SetTestDefaults(extensions ...func() Extension) { testDefaults = extensions }
