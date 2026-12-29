package artifacts

import (
	"bytes"
	"regexp"
)

// confinedHead starts every document published from a sandbox. A person's
// browser renders artifacts with that person's network access, so an active
// document could carry sandboxed data past the sandbox's allowlist as soon as
// someone opens it. Being part of the document, the policy also holds in
// downloads and on other hosts. The charset comes first so the bytes checked
// here are read the same way by every browser.
const confinedHead = `<!doctype html><meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; media-src data:; form-action 'none'">` + "\n"

// unconfinable matches markup that can reach the network despite the policy:
// a refresh navigates, and link hints resolve host names. Scripts would only
// be blocked silently, so they are refused here too. Escaped text ("&lt;link")
// does not match, and browsers do not decode entities in names.
var unconfinable = regexp.MustCompile(`(?i)<(script|link)|http-equiv`)

// confine returns a sandboxed session's document with the policy in front. A
// document that already has it, read back for editing, keeps one copy.
func confine(content []byte) ([]byte, error) {
	content = bytes.TrimPrefix(content, []byte(confinedHead))
	if found := unconfinable.Find(content); found != nil {
		return nil, invalid("artifacts from a sandbox are static documents: remove `" + string(found) + "` (see artifact_docs). If it is text, escape it")
	}
	return append([]byte(confinedHead), content...), nil
}
