package handlers

import (
	"fmt"
	"net/http"
	"net/mail"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/iag/fleet-tool/backend/internal/auth"
	"github.com/iag/fleet-tool/backend/internal/store"
)

// maxListEmails keeps one request from turning into a mailshot.
const maxListEmails = 20

// RegisterRequestEmails mounts Fleet Settings → Request emails: who is told
// about new vehicle requests, new fuel requests, and fuel requests passed to
// Procurement. Kept by the people who decide on vehicle requests.
func RegisterRequestEmails(api *gin.RouterGroup, repo *store.Repository) {
	g := api.Group("/request-emails", auth.RequirePerm("approve_service_request"))
	g.GET("", func(c *gin.Context) { writeEmailLists(c, repo) })
	g.PUT("", func(c *gin.Context) {
		var body map[string][]string
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "send the lists as email addresses"})
			return
		}
		var changed []string
		for list, emails := range body {
			if _, ok := deskOf[list]; !ok {
				c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("there is no %q list", list)})
				return
			}
			clean, err := cleanEmails(emails)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			body[list] = clean
			changed = append(changed, fmt.Sprintf("%s: %d", list, len(clean)))
		}
		ctx, user := c.Request.Context(), currentUser(c, repo)
		if err := repo.Notifications.PutEmailLists(ctx, body, user); err != nil {
			respondError(c, err)
			return
		}
		repo.LogBest(ctx, "update", "request_emails", "", strings.Join(changed, ", "), user)
		writeEmailLists(c, repo)
	})
}

func writeEmailLists(c *gin.Context, repo *store.Repository) {
	lists, err := repo.Notifications.EmailLists(c.Request.Context())
	if err != nil {
		respondError(c, err)
		return
	}
	for list := range deskOf {
		if lists[list] == nil {
			lists[list] = []string{}
		}
	}
	c.JSON(http.StatusOK, lists)
}

// cleanEmails trims, drops blanks and repeats, and refuses what cannot get mail.
func cleanEmails(in []string) ([]string, error) {
	out, seen := []string{}, map[string]bool{}
	for _, e := range in {
		e = strings.TrimSpace(e)
		if e == "" || seen[strings.ToLower(e)] {
			continue
		}
		a, err := mail.ParseAddress(e)
		if err != nil || a.Address != e || !canReceiveMail(e) {
			return nil, fmt.Errorf("%s is not an email address that can receive mail", e)
		}
		seen[strings.ToLower(e)] = true
		out = append(out, e)
	}
	if len(out) > maxListEmails {
		return nil, fmt.Errorf("a list holds up to %d addresses", maxListEmails)
	}
	return out, nil
}
