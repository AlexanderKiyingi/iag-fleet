package handlers

import (
	"github.com/alvor-technologies/iag-platform-go/authclient"
	"github.com/alvor-technologies/iag-platform-go/idempotency"
	platformmw "github.com/alvor-technologies/iag-platform-go/middleware"
	"github.com/gin-gonic/gin"

	"github.com/iag/fleet-tool/backend/internal/ctxkeys"
)

const repeatGuardKey = "fleet.repeatGuard"

// UseRepeatProtection makes record writes safe to send twice. A request with an
// Idempotency-Key runs once; sending it again returns the first answer with
// "Idempotent-Replayed: true". Requests without the header are unchanged.
//
// Only successful writes are remembered. One that was refused can be sent again
// unchanged, as an offline edit must be when it arrives before its record.
//
// It only makes the guard available. The routes run it through repeatSafe,
// after their permission check, so a caller who has lost a permission is not
// shown an old answer.
func UseRepeatProtection(rg *gin.RouterGroup, keys *idempotency.Store) {
	// StaleAfter stays zero. If the process dies between saving a record and
	// storing the answer, the key answers 409 until it is pruned: the sender
	// then reads the record by its id. Running the write again could save it
	// twice.
	guard := idempotency.Middleware(keys, idempotency.Options{Mode: idempotency.Optional, SuccessOnly: true})
	rg.Use(func(c *gin.Context) { c.Set(repeatGuardKey, guard) })
}

// repeatSafe goes on a write route, after the permission check. It does nothing
// unless UseRepeatProtection ran.
func repeatSafe(c *gin.Context) {
	guard, ok := c.Value(repeatGuardKey).(gin.HandlerFunc)
	if !ok {
		return
	}
	claims, ok := c.Value(ctxkeys.Claims).(*authclient.Claims)
	if !ok || claims.Subject == "" {
		// Keys belong to a caller. With no known caller everyone would share
		// them, and one person could be given another's answer.
		return
	}
	c.Set(platformmw.CtxPrincipalID, claims.Subject)
	guard(c)
}
