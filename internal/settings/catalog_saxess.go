package settings

func saxessDefinitions() []Definition {
	return []Definition{
		{"saxess.enabled", "false", "Initial state of the saxess addon. Change the Addon object after install.", boolean},
		{"saxess.host", "", "DNS name of the saxess addon, the address of the sAxess Pro app. Empty means saxess.<platform.host>.", domainName},
	}
}
