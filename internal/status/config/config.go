package config

const (
	Key = "status"
	// Maximum duration per report section before it is skipped and counted as late
	Timeout = Key + ".timeout"
	// Maximum duration for deep reports that perform network service checks
	CheckTimeout = Key + ".check_timeout"
	// Address that receives outbound status reports; its t query parameter holds the bearer credential (reports are off when blank)
	ReportURL = Key + ".report_url"
)

// Environment variables that set ReportURL, the second being the name hosting deployments stamp for this contract.
const (
	ReportURLVariable = "ICEBATH_STATUS_REPORT_URL"
	ReportURLStamped  = "GATEWAY_STATUS_REPORT_URL"
)
