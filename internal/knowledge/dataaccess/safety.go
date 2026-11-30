package dataaccess

import (
	"regexp"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

// A contract is descriptive metadata. It has no use for a URL, a credential,
// a query, a template or a data value, so none of them may appear in any
// string of it.
var (
	urlRE      = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]{1,15}://`)
	credURLRE  = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]{1,15}://[^/\s]*@`)
	emailRE    = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
	longDigits = regexp.MustCompile(`\d{9,}|(?:\d[ -]?){13,19}`)
	ibanRE     = regexp.MustCompile(`\b[A-Z]{2}\d{2}[A-Z0-9]{10,30}\b`)
	sqlRE      = regexp.MustCompile(`(?i)\b(?:select|insert|update|delete|drop|alter|truncate|create|grant|merge|exec|execute|call)\b.{0,200}?\b(?:from|into|table|set|where|values|procedure|function|database)\b`)
	jsonRowRE  = regexp.MustCompile(`\[\s*\{|\{\s*"[^"]{1,64}"\s*:`)
	templateRE = regexp.MustCompile("\\{\\{|\\}\\}|\\$\\{|\\$\\(|<%|%>|`|<script|#!|\\\\x[0-9a-fA-F]{2}|\\|\\||&&|\\bsudo\\b|\\bbash\\b|\\bsh -c\\b")
	hexDigest  = regexp.MustCompile(`(?i)\b(?:sha256:)?[0-9a-f]{32,64}\b`)
	filePathRE = regexp.MustCompile(`(?:^|\s)(?:/etc/|/var/|/home/|~/|[A-Za-z]:\\)`)

	secretWords = map[string]bool{
		"secret": true, "password": true, "passwd": true, "token": true, "apikey": true, "key": true, "credential": true,
		"credentials": true, "bearer": true, "private": true, "cred": true,
	}
)

// scanText returns a finding code for s, or "". A credential outranks a plain
// URL.
func scanText(s string) string {
	switch {
	case credURLRE.MatchString(s):
		return "credential-in-contract"
	case len(policy.ScanSecrets("contract", s)) > 0:
		return "credential-in-contract"
	case urlRE.MatchString(s):
		return "url-not-allowed"
	case templateRE.MatchString(s):
		return "executable-template"
	case sqlRE.MatchString(s):
		return "sql-statement"
	case jsonRowRE.MatchString(s):
		return "raw-rows"
	case emailRE.MatchString(s), longDigits.MatchString(hexDigest.ReplaceAllString(s, " ")), ibanRE.MatchString(s):
		return "customer-literal"
	case filePathRE.MatchString(s):
		return "url-not-allowed"
	}
	return ""
}

// secretNamed reports a name made of credential vocabulary, such as an auth
// reference that spells out a token or password.
func secretNamed(name string) bool {
	for _, tok := range tokenSplit.Split(strings.ToLower(name), -1) {
		if secretWords[tok] {
			return true
		}
	}
	return false
}

// rowKeys are field names that hold data rather than describe access.
var rowKeys = map[string]bool{
	"rows": true, "row": true, "records": true, "record": true, "payload": true, "sample": true, "samples": true,
	"result": true, "results": true, "response": true, "body": true, "data": true, "dump": true, "values": true,
}

// freeFormNames are parameter names that invite an unbounded query, command
// or address. A contract takes identifiers, not statements.
var freeFormNames = map[string]bool{
	"sql": true, "query": true, "statement": true, "expression": true, "expr": true, "command": true, "cmd": true,
	"script": true, "shell": true, "code": true, "filterexpression": true, "where": true, "raw": true, "rawquery": true,
	"url": true, "uri": true, "endpoint": true, "host": true, "hostname": true, "dsn": true, "connectionstring": true,
	"password": true, "token": true, "secret": true, "apikey": true, "authorization": true, "credential": true,
	"credentials": true, "template": true, "regex": true, "jq": true, "groovy": true, "lua": true, "javascript": true,
}

func freeFormName(name string) bool {
	norm := strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(name))
	return freeFormNames[norm]
}
