package handlers

import (
	"context"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/simonlewi/levelmix/core/internal/credits"
	"github.com/simonlewi/levelmix/pkg/storage"
)

// PackPricer returns a Stripe price's amounts in minor units per currency
// ("eur", "sek", "usd"), including its currency_options. Implemented by the Stripe adapter.
type PackPricer interface {
	UnitAmounts(ctx context.Context, priceID string) (map[string]int64, error)
}

type cachedAmounts struct {
	amounts map[string]int64
	at      time.Time
}

type PricingHandler struct {
	// nil unless CREDITS_ENABLED
	credits *credits.Service
	pricer  PackPricer // nil when Stripe is not configured; packs then show without a price
	users   storage.MetadataStorage

	mu    sync.Mutex
	cache map[string]cachedAmounts // by Stripe price ID
}

func NewPricingHandler() *PricingHandler {
	return &PricingHandler{}
}

// EnableCredits switches /pricing to the credits-first page.
func (h *PricingHandler) EnableCredits(svc *credits.Service, pricer PackPricer, users storage.MetadataStorage) {
	h.credits = svc
	h.pricer = pricer
	h.users = users
	h.cache = map[string]cachedAmounts{}
}

func (h *PricingHandler) ShowPricing(c *gin.Context) {
	templateData := gin.H{
		"CurrentPage": "pricing",
		"PageTitle":   "Pricing",
	}

	if h.credits != nil {
		cur := displayCurrency(c.Query("cur"), c.GetHeader("CF-IPCountry"))
		templateData["CreditsEnabled"] = true
		templateData["Currency"] = cur
		templateData["CreditPacks"] = h.packViews(c.Request.Context(), cur)
		templateData["IsSubscriber"] = h.isSubscriber(c)
	}

	// IMPORTANT: Use GetTemplateData to add common variables like IsLoggedIn
	templateData = GetTemplateData(c, templateData)

	c.HTML(http.StatusOK, "pricing.html", templateData)
}

// ShowHome renders the home page. With credits on, its pricing preview shows the packs.
func (h *PricingHandler) ShowHome(c *gin.Context) {
	templateData := gin.H{
		"CurrentPage": "home",
	}

	if h.credits != nil {
		cur := displayCurrency(c.Query("cur"), c.GetHeader("CF-IPCountry"))
		templateData["CreditsEnabled"] = true
		templateData["Currency"] = cur
		templateData["CreditPacks"] = h.packViews(c.Request.Context(), cur)
	}

	c.HTML(http.StatusOK, "home.html", GetTemplateData(c, templateData))
}

type creditPackView struct {
	ID         string
	Name       string
	Credits    int64
	AudioHours string
	Price      string // "" when unknown
	InclVAT    bool
}

func (h *PricingHandler) packViews(ctx context.Context, cur string) []creditPackView {
	packs, err := h.credits.Packs(ctx)
	if err != nil {
		log.Printf("pricing: list credit packs: %v", err)
		return nil
	}
	views := make([]creditPackView, 0, len(packs))
	for _, p := range packs {
		v := creditPackView{
			ID:         p.ID,
			Name:       p.Name,
			Credits:    p.Credits,
			AudioHours: formatMediaTime(p.Units), // audio: 1 unit per second
			InclVAT:    cur == "eur" || cur == "sek",
		}
		if amount, ok := h.amount(ctx, p.StripePriceID, cur); ok {
			v.Price = formatPrice(cur, amount)
		}
		views = append(views, v)
	}
	return views
}

// amount looks up a pack price in Stripe, cached for an hour per price.
func (h *PricingHandler) amount(ctx context.Context, priceID, cur string) (int64, bool) {
	if h.pricer == nil || priceID == "" {
		return 0, false
	}
	h.mu.Lock()
	cached, ok := h.cache[priceID]
	h.mu.Unlock()
	if !ok || time.Since(cached.at) > time.Hour {
		amounts, err := h.pricer.UnitAmounts(ctx, priceID)
		if err != nil {
			log.Printf("pricing: stripe price %s: %v", priceID, err)
			return 0, false
		}
		cached = cachedAmounts{amounts: amounts, at: time.Now()}
		h.mu.Lock()
		h.cache[priceID] = cached
		h.mu.Unlock()
	}
	a, ok := cached.amounts[cur]
	return a, ok
}

// displayCurrency mirrors checkoutCurrency in the enterprise credits checkout:
// ?cur= override, else CF-IPCountry (SE -> sek, US -> usd), else eur.
func displayCurrency(override, country string) string {
	switch c := strings.ToLower(strings.TrimSpace(override)); c {
	case "eur", "sek", "usd":
		return c
	}
	switch strings.ToUpper(country) {
	case "SE":
		return "sek"
	case "US":
		return "usd"
	}
	return "eur"
}

// formatPrice renders minor units: "€6", "€6.50", "$7", "69 kr".
func formatPrice(cur string, minor int64) string {
	n := strconv.FormatInt(minor/100, 10)
	if minor%100 != 0 {
		n = strconv.FormatFloat(float64(minor)/100, 'f', 2, 64)
	}
	switch cur {
	case "eur":
		return "€" + n
	case "usd":
		return "$" + n
	case "sek":
		return n + " kr"
	}
	return n + " " + strings.ToUpper(cur)
}

// formatMediaTime shows seconds of media as "6 h", "1.5 h" or "40 min".
func formatMediaTime(seconds int64) string {
	if seconds >= 3600 {
		s := strconv.FormatFloat(float64(seconds)/3600, 'f', 1, 64)
		return strings.TrimSuffix(s, ".0") + " h"
	}
	return strconv.FormatInt(seconds/60, 10) + " min"
}

// isSubscriber reports whether the logged-in user has a paid plan (tier 2 or 3).
// Cancelling in the Stripe portal resets the tier to free via the subscription webhook.
func (h *PricingHandler) isSubscriber(c *gin.Context) bool {
	userID, ok := c.Get("UserID")
	if !ok || userID == "" {
		return false
	}
	user, err := h.users.GetUser(c.Request.Context(), userID.(string))
	if err != nil {
		log.Printf("pricing: get user: %v", err)
		return false
	}
	return user.SubscriptionTier > 1
}
