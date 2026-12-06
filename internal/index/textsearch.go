package index

import "fmt"

// DefaultTextSearchConfig is the PostgreSQL text-search configuration used
// when none is set. Every release indexed before the setting existed was
// built with it.
const DefaultTextSearchConfig = "english"

// textSearchConfigs is the allowlist of text-search configurations a
// workspace may choose: the configurations PostgreSQL 19 installs in
// pg_catalog. esperanto, estonian and polish are new in 19. A name outside it
// is refused before it reaches SQL, and a name in it that the server does not
// have (one of those three on an older server) is refused by set_config.
var textSearchConfigs = map[string]bool{
	"simple": true, "arabic": true, "armenian": true, "basque": true, "catalan": true,
	"danish": true, "dutch": true, "english": true, "esperanto": true, "estonian": true, "finnish": true, "french": true,
	"german": true, "greek": true, "hindi": true, "hungarian": true, "indonesian": true,
	"irish": true, "italian": true, "lithuanian": true, "nepali": true, "norwegian": true,
	"polish": true, "portuguese": true, "romanian": true, "russian": true, "serbian": true, "spanish": true,
	"swedish": true, "tamil": true, "turkish": true, "yiddish": true,
}

// ValidateTextSearchConfig reports whether name may be used as a workspace's
// text-search configuration. Empty means the default.
func ValidateTextSearchConfig(name string) error {
	if name == "" || textSearchConfigs[name] {
		return nil
	}
	return fmt.Errorf("unknown text search config %q", name)
}

// tsConfig is the configuration the service indexes and queries with. It is
// only ever passed as a bind parameter. retrieval.Config.Validate refuses a
// name outside the allowlist, and PostgreSQL refuses a name it does not have,
// so a wrong value fails the read or the index write instead of silently
// matching with another configuration.
func (s *Service) tsConfig() string {
	if s.TextSearchConfig == "" {
		return DefaultTextSearchConfig
	}
	return s.TextSearchConfig
}
