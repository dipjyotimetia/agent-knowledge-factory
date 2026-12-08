package index

// SetAfterEnter installs a hook that runs inside a section read after its
// release check.
func SetAfterEnter(s *Service, f func()) { s.hooks.afterEnter = f }

// SetBeforeStageCommit installs a hook that runs inside candidate staging
// after the bulk insert, before the transaction commits.
func SetBeforeStageCommit(s *Service, f func()) { s.hooks.beforeStageCommit = f }

// TextSearchConfigs returns the allowlist of text-search configurations.
func TextSearchConfigs() map[string]bool { return textSearchConfigs }

// LexicalSearchSQL is the item search statement, for plan tests.
func LexicalSearchSQL() string { return lexicalSearchSQL() }
