package saltcontent

import _ "embed"

//go:embed _runners/vcf_keys.py
var KeyRunner string

//go:embed _modules/vcf_keys.py
var KeyModule string

const (
	KeyRunnerSaltenv = "base"
	KeyRunnerPath    = "/_runners/vcf_keys.py"
	KeyModulePath    = "/_modules/vcf_keys.py"
)
