package core

import "regexp"

// MainQid is the queue that runs without an event.
const MainQid = "main"

var qidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ValidQid: a queue id is "main" or a lower-case event uuid.
func ValidQid(s string) bool { return s == MainQid || qidRe.MatchString(s) }
