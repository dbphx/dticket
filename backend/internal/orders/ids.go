package orders

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// Deterministic id namespaces (07 D5). Generated once; NEVER change them: a retry after a lost idempotency
// row finds the committed order only because it derives the same id.
var (
	nsOrder   = uuid.MustParse("15d0bd70-d776-418e-8d7e-5f97ebb91732")
	nsAttempt = uuid.MustParse("3f4fd66e-1d2f-4047-82b4-e81ac95d4b2c")
)

// OrderID = UUIDv5(nsOrder, customerId + "|" + Idempotency-Key) (07 D5).
func OrderID(customerID, key string) string {
	return uuid.NewSHA1(nsOrder, []byte(customerID+"|"+key)).String()
}

// AttemptID = UUIDv5(nsAttempt, orderId + "|" + Idempotency-Key) (07 D5).
func AttemptID(orderID, key string) string {
	return uuid.NewSHA1(nsAttempt, []byte(orderID+"|"+key)).String()
}

// ProviderRef is the gateway reference of an attempt: std base32 (upper case, no padding) of the attempt
// id's 16 bytes, first 20 characters.
func ProviderRef(attemptID string) string {
	id := uuid.MustParse(attemptID)
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(id[:])[:20]
}

// crockford is Crockford's base32 alphabet (no I, L, O, U).
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

var vnZone = time.FixedZone("ICT", 7*3600)

// orderCode is the human-readable order code (02 §1.2): "DT" + yymmdd (Vietnam time) + 6 Crockford base32
// characters derived from the order id and salt. Deterministic for a given (orderID, salt): the create path
// bumps salt when the code is taken (orders.code UNIQUE).
func orderCode(orderID string, at time.Time, salt int) string {
	sum := sha256.Sum256([]byte(orderID + "|" + strconv.Itoa(salt)))
	n := binary.BigEndian.Uint32(sum[:4])
	b := make([]byte, 6)
	for i := 5; i >= 0; i-- {
		b[i] = crockford[n&31]
		n >>= 5
	}
	return "DT" + at.In(vnZone).Format("060102") + string(b)
}
