package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// The Logistics desk's own records — shipments, named routes, lane rates,
// record notes, shipment documents and carriers — moved to
// iag-logistics-service (gateway /api/v1/logistics, the same paths and JSON).
// Fleet keeps proof of delivery (trip_pods, with shipment_ref naming the
// shipment), corridor cargo, trips, vehicles and drivers.
//
// The old paths answer 410 Gone with where the records went, rather than 404,
// so a stale tab or script says what happened instead of looking broken.
var retiredLogisticsPaths = []string{
	"/shipments", "/named-routes", "/lane-rates", "/record-notes", "/shipment-documents", "/carriers",
}

func retiredLogistics(c *gin.Context) {
	c.JSON(http.StatusGone, gin.H{
		"error":   "moved to iag-logistics-service: use /api/v1/logistics" + c.FullPath(),
		"service": "logistics",
	})
}

// RegisterRetiredLogisticsRoutes answers every method on the moved paths.
func RegisterRetiredLogisticsRoutes(api *gin.RouterGroup) {
	for _, p := range retiredLogisticsPaths {
		api.Any(p, retiredLogistics)
		api.Any(p+"/*rest", retiredLogistics)
	}
}
