package kinetica

// The request retry rules: whether a request that failed is sent again to the
// same server, and if not, whether it fails over to another cluster or is
// reported.
//
// Two things decide it. The first is what the server said, read before its
// status: a 503 can report a server that is offline, which a re-send cannot
// change, or one that is busy, which it may. The second is whether the server
// can have acted on the request: a request that never reached it, or was lost
// before it was written in full, cannot have been applied, and is re-sent; one
// lost after that may have been, and is re-sent only if a second copy is
// harmless: a bulk-insert batch into a table with a primary key, a read the
// client sends itself, or a file listing.
//
// One reply is re-sent after a wait: a rank rebuilding its HA client after
// its cluster came back online refuses the requests it would publish, before
// handling them, for the few seconds the rebuild takes. A re-send at once
// would spend the budget before the rank is ready, and a failover would be
// undone by the fail-back poller, back to the same rank.
//
// Re-sends are counted against one budget per request, spent by the transport;
// no other layer re-sends to the same server.

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Messages reporting a server state that a second copy of the request would
// meet again, besides those in submit.go.
const (
	dbStartingUpErrorMessage = "Kinetica is starting up"
	dbRankDownErrorMessage   = "Kinetica is currently unable to process this message"
	dbAdminOnlyErrorMessage  = "Kinetica is restricted to admin users only"
)

// serverStateMessages are the messages of a reply reporting a server state.
var serverStateMessages = []string{
	dbExitingErrorMessage,
	dbShuttingDownErrorMessage,
	dbOfflineErrorMessage,
	dbStartingUpErrorMessage,
	dbRankDownErrorMessage,
	dbAdminOnlyErrorMessage,
	dbSystemLimitedErrorMessage,
	dbDrainingHAQErrorMessage,
	dbQPDownErrorMessage,
}

// serverStateReasons are the reason phrases, in lower case, of a 503 reporting
// a server state. Two states, migrating and irrecoverable, are shown only
// here; the others are also in the message, but the reason phrase is the one
// part of the reply every encoding shares.
var serverStateReasons = []string{
	"exiting", "offline", "starting", "rank down", "admin only", "system limited", "migrating", "irrecoverable",
}

// rankNotReadyMessage matches the messages of a rank rebuilding its HA
// client, the producer that publishes the writes it stores and the consumer
// that replays the other cluster's, after its cluster came back online. The
// server sends them as 400s, but the message decides, whatever the status. A
// third message with the same "[HA] Unavailable" prefix, a draining HA queue,
// is a server state instead.
var rankNotReadyMessage = regexp.MustCompile(`Unavailable: (?:Producer not available|Consumer not created)`)

// The wait before re-sending a request a rank was not ready for: the first,
// doubled before each re-send after it, up to the longest.
var (
	rankNotReadyFirstWait = time.Second
	rankNotReadyMaxWait   = 8 * time.Second
)

// headHostManagerOnlyMessage is the message of a request sent to a host
// manager other than the head's.
const headHostManagerOnlyMessage = "only accessible from head host manager"

// rankFailureMessage matches the messages reporting that a rank failed while
// handling the request.
var rankFailureMessage = regexp.MustCompile(`Rank \d+ non-responsive|Failed to send insert request to other rank|` +
	`failed to process MH insert redirect`)

// rankFailureReason is the reason phrase, in lower case, of a failure sending
// between the server's ranks.
const rankFailureReason = "network error"

// primaryKeyCollisionMessage is what a rank reports, as a record error or a
// warning for the batch, when it skips a record whose primary key matches
// one already stored.
const primaryKeyCollisionMessage = "Primary Key already exists"

// repeatableEndpoints are the endpoints whose requests are repeatable whoever
// sends them: listings with no options, which read and change nothing.
var repeatableEndpoints = []string{"/show/files", "/show/directories"}

// replyAction is what the client does with a reply that failed.
type replyAction int

const (
	// replyResend: re-send it within the budget, then fail over.
	replyResend replyAction = iota
	// replyFailOver: fail over without re-sending.
	replyFailOver
	// replyRankFailure: fail over, re-sending only a repeatable request within
	// the budget.
	replyRankFailure
	// replyReport: report it to the caller, without re-sending or failing
	// over.
	replyReport
	// replyRankNotReady: re-send it within the budget, waiting before each
	// re-send (rankNotReadyWait), then fail over.
	replyRankNotReady
)

// classifyReply decides what the client does with a reply that failed, from
// what the server said, message, and then from its status and reason phrase.
func classifyReply(status int, reason, message string) replyAction {
	if rankNotReadyMessage.MatchString(message) {
		return replyRankNotReady
	}
	if isServerState(status, reason, message) {
		return replyFailOver
	}
	if strings.Contains(message, headHostManagerOnlyMessage) {
		return replyReport
	}
	if isRankFailure(status, reason, message) {
		return replyRankFailure
	}
	switch status {
	case 502, 503, 504:
		return replyResend
	case 500:
		return replyFailOver
	}
	return replyReport
}

// rankNotReadyWait is how long to wait before re-sending a request a rank was
// not ready for, given how many times the request has already waited: the
// first wait, then twice as long before each re-send after it, and at most the
// longest. A rank takes seconds to rebuild its HA client, so the waits are
// what let a request's budget of re-sends outlast the rebuild.
func rankNotReadyWait(waitsSoFar int) time.Duration {
	wait := rankNotReadyFirstWait << min(waitsSoFar, 30)
	if wait <= 0 || wait > rankNotReadyMaxWait {
		return rankNotReadyMaxWait
	}
	return wait
}

// isServerState reports whether a reply reports a server state that a second
// copy of the request would meet again.
func isServerState(status int, reason, message string) bool {
	if message != "" {
		for _, state := range serverStateMessages {
			if strings.Contains(message, state) {
				return true
			}
		}
	}
	if status != 503 {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(reason))
	for _, state := range serverStateReasons {
		if lower == state {
			return true
		}
	}
	return false
}

// isRankFailure reports whether a reply reports that a rank failed while
// handling the request.
func isRankFailure(status int, reason, message string) bool {
	if message != "" && rankFailureMessage.MatchString(message) {
		return true
	}
	return status == 503 && strings.ToLower(strings.TrimSpace(reason)) == rankFailureReason
}

// isPrimaryKeyCollision reports whether a record error, or a warning for the
// batch, reports a primary key collision: a record skipped because its key
// matches one already stored.
func isPrimaryKeyCollision(message string) bool {
	return strings.Contains(message, primaryKeyCollisionMessage)
}

// isRepeatableEndpoint reports whether a request to path, the path of a
// request URL, is repeatable whoever sends it.
func isRepeatableEndpoint(path string) bool {
	for _, endpoint := range repeatableEndpoints {
		if strings.HasSuffix(path, endpoint) {
			return true
		}
	}
	return false
}

// textReplyMessageLimit is how many characters of a text reply's body are
// read as its message: a gateway's error page or a short server message is
// well within it.
const textReplyMessageLimit = 4096

// isTextReply reports whether a reply's body is text, such as an HTML page
// from a proxy, rather than an answer in one of the server's encodings.
func isTextReply(raw *rawResponse) bool {
	return raw.hasContentType && strings.HasPrefix(raw.contentType, "text")
}

// textReplyMessage returns the message of a text reply: the start of its
// body, up to textReplyMessageLimit characters.
func textReplyMessage(body []byte) string {
	// A character is at most utf8.UTFMax bytes
	if len(body) > textReplyMessageLimit*utf8.UTFMax {
		body = body[:textReplyMessageLimit*utf8.UTFMax]
	}
	text := lossyUTF8String(body)
	characters := 0
	for at := range text {
		if characters == textReplyMessageLimit {
			return text[:at]
		}
		characters++
	}
	return text
}

// replyMessage returns what the server said in a reply that failed, in
// whichever encoding it used: the start of a text reply's body (an HTML page
// from a proxy, say), the message of an Avro ERROR envelope, or the "message"
// of a JSON object. A reply that says nothing readable gives "".
func replyMessage(raw *rawResponse) string {
	if isTextReply(raw) {
		return textReplyMessage(raw.body)
	}
	if trimmed := strings.TrimLeft(string(raw.body), " \t\r\n"); strings.HasPrefix(trimmed, "{") {
		object, err := parseOrderedJSON(trimmed)
		if err != nil || object.kind != ojsonObject {
			return ""
		}
		if message, ok := object.get("message"); ok && message.kind != ojsonNull {
			return message.displayText()
		}
		return ""
	}
	if wrapper, err := decodeWrapper(raw.body); err == nil && wrapper.status == "ERROR" {
		return wrapper.message
	}
	return ""
}

// failedReply reports whether a reply failed, and what the server said in it:
// one with an error status, a text reply whatever its status, as it is never
// an answer, or an Avro ERROR envelope whatever its status, as the server's
// message decides before its status. A reply with a success status is read
// only as far as an Avro envelope's status and message, so a large answer is
// not parsed here.
func failedReply(raw *rawResponse) (bool, string) {
	if raw.status >= 300 || isTextReply(raw) {
		return true, replyMessage(raw)
	}
	if wrapper, err := decodeWrapper(raw.body); err == nil && wrapper.status == "ERROR" {
		return true, wrapper.message
	}
	return false, ""
}

// retryPolicy is how one request is re-sent to the same server, and what its
// re-sends left behind. It belongs to one request.
type retryPolicy struct {
	// budget is how many times the request may be re-sent to the same
	// server; connectionBudget gives it the connection's maxRetries.
	budget int
	// repeatable says that a second copy is harmless even if the server
	// applied the first.
	repeatable bool
	// uncertainFailure is set when the request was re-sent after a failure
	// that leaves an earlier copy's outcome unknown: the failure, as
	// reported.
	uncertainFailure string
}

// connectionBudget is a retryPolicy budget of the connection's maxRetries,
// rather than one of the request's own.
const connectionBudget = -1

type retryPolicyKey struct{}

// withRetryPolicy returns ctx carrying policy for the one request sent with
// it. A bulk-insert batch is sent this way, with the inserter's own budget
// and, into a table with a primary key, as repeatable. Derive it for that send
// alone: a request nested under ctx would take the policy too.
func withRetryPolicy(ctx context.Context, policy *retryPolicy) context.Context {
	return context.WithValue(ctx, retryPolicyKey{}, policy)
}

// retryPolicyOf returns the policy ctx carries, or nil.
func retryPolicyOf(ctx context.Context) *retryPolicy {
	policy, _ := ctx.Value(retryPolicyKey{}).(*retryPolicy)
	return policy
}

type ownReadKey struct{}

// withOwnRead returns ctx marking the requests sent with it as reads the
// client sends itself: the connection's and the fail-back poller's checks
// while connecting, and the metadata reads its BulkInserter, RecordRetriever
// and types make. Such a read is repeatable: a second copy cannot apply
// anything twice. A caller's own call to the same endpoint is not marked, as a
// caller picks its options, and some make an answer expensive. Mark only the
// read itself: a request nested under ctx would be marked too.
func withOwnRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownReadKey{}, true)
}

// isOwnRead reports whether ctx marks its requests as the client's own reads.
func isOwnRead(ctx context.Context) bool {
	own, _ := ctx.Value(ownReadKey{}).(bool)
	return own
}
