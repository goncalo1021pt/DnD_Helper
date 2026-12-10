package http

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alexedwards/scs/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/goncalo1021pt/questboard/backend/internal/accounts"
	"github.com/goncalo1021pt/questboard/backend/internal/api"
	"github.com/goncalo1021pt/questboard/backend/internal/auth"
	"github.com/goncalo1021pt/questboard/backend/internal/db"
	"github.com/goncalo1021pt/questboard/backend/internal/events"
	"github.com/goncalo1021pt/questboard/backend/internal/live"
	"github.com/goncalo1021pt/questboard/backend/internal/mail"
	"github.com/goncalo1021pt/questboard/backend/internal/metrics"
	"github.com/goncalo1021pt/questboard/backend/internal/notify"
	"github.com/goncalo1021pt/questboard/backend/internal/webhooks"
)

// Server implements the generated api.StrictServerInterface.
type Server struct {
	pool     *pgxpool.Pool
	queries  *db.Queries
	fogCache *fogImageCache
	// hub fans live nudges out to open streams (#109). Never nil in a running
	// server; a nil hub simply means nobody is listening, which is what the
	// unit tests construct.
	hub *live.Hub
	// mailer and baseURL serve the one email a handler sends itself — the
	// created-token tripwire (#294). nil mailer = no email, as in tests.
	mailer  mail.Mailer
	notify  *notify.Service
	baseURL string
	// limiter is the ceilings (#314); nil means none, as in tests.
	limiter *limiter
	// events is the catalogue (#315); nil emits into silence, as in tests.
	events *events.Bus
	// webhooks registers and pings subscriptions (#295); nil in tests.
	webhooks *webhooks.Service
	// friendMisses counts tags that answered nobody (#387); nil counts nothing.
	friendMisses *missLedger
	// deletionMisses counts wrong answers to "are you sure" (#322): a password
	// guessed at an open session is the walk-up the question exists to stop.
	deletionMisses *missLedger
	// sessions ends an account's sessions when it is scheduled for deletion;
	// nil in tests, where there are none. accounts holds the grace period.
	sessions *scs.SessionManager
	accounts *accounts.Service
}

func NewServer(pool *pgxpool.Pool) *Server {
	return &Server{
		pool: pool, queries: db.New(pool),
		fogCache: newFogImageCache(), hub: live.New(),
		friendMisses: newMissLedger(), deletionMisses: newMissLedger(),
	}
}

// Hub exposes the fan-out so the router can close it on shutdown.
func (s *Server) Hub() *live.Hub { return s.hub }

// GetHealth reports liveness and database reachability.
func (s *Server) GetHealth(ctx context.Context, _ api.GetHealthRequestObject) (api.GetHealthResponseObject, error) {
	if err := s.pool.Ping(ctx); err != nil {
		return api.GetHealth503JSONResponse{Status: api.Degraded}, nil
	}
	return api.GetHealth200JSONResponse{Status: api.Ok}, nil
}

// GetCurrentUser returns the authenticated user and their campaign memberships.
func (s *Server) GetCurrentUser(ctx context.Context, _ api.GetCurrentUserRequestObject) (api.GetCurrentUserResponseObject, error) {
	uid, ok := auth.UserID(ctx)
	if !ok {
		return api.GetCurrentUser401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}

	user, err := s.queries.GetUserByID(ctx, uid)
	if err != nil {
		return api.GetCurrentUser401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	memberships, err := s.listMemberships(ctx, uid)
	if err != nil {
		return nil, err
	}

	out := toAPIUser(user)
	// What is waiting on them, carried by the payload the shell already
	// fetches (#181). A badge with a poll of its own is how a header becomes
	// the most expensive thing on every page.
	if waiting, err := s.queries.CountWaiting(ctx, uid); err == nil {
		out.Waiting = &struct {
			Requests int `json:"requests"`
			Unread   int `json:"unread"`
		}{Requests: int(waiting.Requests), Unread: int(waiting.Unread)}
	}

	return api.GetCurrentUser200JSONResponse{
		User:      out,
		Campaigns: memberships,
	}, nil
}

// UpdateCurrentUser lets somebody choose the name the table knows them by
// (#302). It marks the name chosen, so a later sign-in through a provider stops
// writing the provider's name over it.
func (s *Server) UpdateCurrentUser(ctx context.Context, request api.UpdateCurrentUserRequestObject) (api.UpdateCurrentUserResponseObject, error) {
	uid, ok := auth.UserID(ctx)
	if !ok {
		return api.UpdateCurrentUser401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	if request.Body == nil {
		return api.UpdateCurrentUser400JSONResponse{BadRequestJSONResponse: api.BadRequestJSONResponse{Error: "a name is required"}}, nil
	}
	name := strings.Join(strings.Fields(request.Body.Name), " ")
	if name == "" {
		return api.UpdateCurrentUser400JSONResponse{BadRequestJSONResponse: api.BadRequestJSONResponse{Error: "a name is required"}}, nil
	}
	if utf8.RuneCountInString(name) > 40 {
		return api.UpdateCurrentUser400JSONResponse{BadRequestJSONResponse: api.BadRequestJSONResponse{Error: "a name is at most 40 characters"}}, nil
	}
	user, err := s.queries.SetUserName(ctx, db.SetUserNameParams{ID: uid, Name: name})
	if err != nil {
		return nil, err
	}
	return api.UpdateCurrentUser200JSONResponse(toAPIUser(user)), nil
}

// ListCampaigns returns the campaigns the caller belongs to.
func (s *Server) ListCampaigns(ctx context.Context, _ api.ListCampaignsRequestObject) (api.ListCampaignsResponseObject, error) {
	uid, ok := auth.UserID(ctx)
	if !ok {
		return api.ListCampaigns401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	memberships, err := s.listMemberships(ctx, uid)
	if err != nil {
		return nil, err
	}
	return api.ListCampaigns200JSONResponse(memberships), nil
}

// CreateCampaign creates a campaign and makes the caller its DM.
func (s *Server) CreateCampaign(ctx context.Context, request api.CreateCampaignRequestObject) (api.CreateCampaignResponseObject, error) {
	uid, ok := auth.UserID(ctx)
	if !ok {
		return api.CreateCampaign401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	if _, restricted := restrictedTable(ctx); restricted {
		return api.CreateCampaign403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil // one table means one table (#294)
	}

	name := ""
	if request.Body != nil {
		name = strings.TrimSpace(request.Body.Name)
	}
	if name == "" || len([]rune(name)) > 120 {
		return api.CreateCampaign400JSONResponse{BadRequestJSONResponse: api.BadRequestJSONResponse{
			Error: "name must be between 1 and 120 characters",
		}}, nil
	}

	// Found it on ground you already have, or on ground of its own (#233).
	// Absent is the default and is what every table did before realms existed.
	var realmID uuid.UUID
	if request.Body != nil && request.Body.RealmId != nil {
		realmID = uuid.UUID(*request.Body.RealmId)
		if realmID != uuid.Nil {
			realm, err := s.queries.GetRealm(ctx, realmID)
			// Somebody else's realm is answered as no realm at all, so the
			// door cannot be used to find out whose settings exist.
			if err != nil || realm.OwnerUserID != uid {
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return nil, err
				}
				return api.CreateCampaign400JSONResponse{BadRequestJSONResponse: api.BadRequestJSONResponse{
					Error: "that realm is not one of yours",
				}}, nil
			}
		}
	}

	// Retry on the (rare) chance of an invite-code collision.
	for attempt := 0; attempt < 5; attempt++ {
		campaign, err := s.createCampaignTx(ctx, name, uid, generateInviteCode(), realmID)
		if err != nil {
			if isUniqueViolation(err) {
				continue
			}
			return nil, err
		}
		metrics.CampaignCreated()
		// Whoever creates a table is its DM, and needs the code to fill it.
		out, err := s.campaignOut(ctx, campaign, true)
		if err != nil {
			return nil, err
		}
		return api.CreateCampaign201JSONResponse(out), nil
	}
	return nil, errors.New("could not generate a unique invite code")
}

// createCampaignTx atomically creates a campaign, the realm it stands on when
// it is founding its own, and the owner's DM membership. All three or none:
// a campaign with no realm cannot exist, the column says so, and a realm minted
// for a campaign that then failed to appear would be a container nobody made.
func (s *Server) createCampaignTx(ctx context.Context, name string, uid uuid.UUID, code string, realmID uuid.UUID) (db.Campaign, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return db.Campaign{}, err
	}
	defer tx.Rollback(ctx)
	qtx := s.queries.WithTx(tx)

	if realmID == uuid.Nil {
		realm, err := realmOfItsOwn(ctx, qtx, name, uid)
		if err != nil {
			return db.Campaign{}, err
		}
		realmID = realm.ID
	}

	campaign, err := qtx.CreateCampaign(ctx, db.CreateCampaignParams{
		Name: name, OwnerUserID: uid, InviteCode: code, RealmID: realmID,
	})
	if err != nil {
		return db.Campaign{}, err
	}
	if _, err := qtx.AddMembership(ctx, db.AddMembershipParams{
		UserID:     uid,
		CampaignID: campaign.ID,
		Role:       db.MembershipRoleDm,
	}); err != nil {
		return db.Campaign{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return db.Campaign{}, err
	}
	return campaign, nil
}

// JoinCampaign adds the caller as a player using a campaign invite code.
func (s *Server) JoinCampaign(ctx context.Context, request api.JoinCampaignRequestObject) (api.JoinCampaignResponseObject, error) {
	uid, ok := auth.UserID(ctx)
	if !ok {
		return api.JoinCampaign401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
	}
	if _, restricted := restrictedTable(ctx); restricted {
		return api.JoinCampaign403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil // one table means one table (#294)
	}
	code := ""
	if request.Body != nil {
		code = normalizeInviteCode(request.Body.Code)
	}
	if code == "" {
		return api.JoinCampaign400JSONResponse{BadRequestJSONResponse: api.BadRequestJSONResponse{
			Error: "an invite code is required",
		}}, nil
	}

	campaign, err := s.queries.GetCampaignByInviteCode(ctx, code)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return api.JoinCampaign404JSONResponse{NotFoundJSONResponse: notFound()}, nil
		}
		return nil, err
	}
	banned, err := s.queries.IsBanned(ctx, db.IsBannedParams{CampaignID: campaign.ID, UserID: uid})
	if err != nil {
		return nil, err
	}
	if banned {
		return api.JoinCampaign403JSONResponse{ForbiddenJSONResponse: api.ForbiddenJSONResponse{
			Error: "you have been barred from this table",
		}}, nil
	}
	if err := s.queries.JoinCampaign(ctx, db.JoinCampaignParams{UserID: uid, CampaignID: campaign.ID}); err != nil {
		return nil, err
	}
	m, err := s.queries.GetMembership(ctx, db.GetMembershipParams{UserID: uid, CampaignID: campaign.ID})
	if err != nil {
		return nil, err
	}
	joined, err := s.campaignOut(ctx, campaign, false)
	if err != nil {
		return nil, err
	}
	name, _ := s.ownerName(ctx, uid)
	aud, audErr := s.everyoneAt(ctx, campaign.ID)
	s.emit(ctx, campaign.ID, events.MemberJoined, aud, audErr, api.MemberEventPayload{
		UserId: openapi_types.UUID(uid), Name: name, Role: string(m.Role),
	})
	// A player walks in holding the code; that is not a reason to hand them a
	// copy of it to keep and pass on.
	return api.JoinCampaign200JSONResponse{
		Campaign: joined,
		Role:     toAPIRole(m.Role),
	}, nil
}

// RegenerateInvite issues a fresh invite code for a campaign (DM only).
func (s *Server) RegenerateInvite(ctx context.Context, request api.RegenerateInviteRequestObject) (api.RegenerateInviteResponseObject, error) {
	campaignID := uuid.UUID(request.CampaignId)
	if _, err := s.queries.GetCampaign(ctx, campaignID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return api.RegenerateInvite404JSONResponse{NotFoundJSONResponse: notFound()}, nil
		}
		return nil, err
	}
	if _, err := s.requireDM(ctx, campaignID); err != nil {
		switch {
		case errors.Is(err, errNoAuth):
			return api.RegenerateInvite401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
		case errors.Is(err, errForbidden):
			return api.RegenerateInvite403JSONResponse{ForbiddenJSONResponse: forbidden()}, nil
		default:
			return nil, err
		}
	}

	for attempt := 0; attempt < 5; attempt++ {
		campaign, err := s.queries.RegenerateInviteCode(ctx, db.RegenerateInviteCodeParams{
			ID: campaignID, InviteCode: generateInviteCode(),
		})
		if err != nil {
			if isUniqueViolation(err) {
				continue
			}
			return nil, err
		}
		// Gated on requireDM above, and the new code is the whole answer.
		out, err := s.campaignOut(ctx, campaign, true)
		if err != nil {
			return nil, err
		}
		return api.RegenerateInvite200JSONResponse(out), nil
	}
	return nil, errors.New("could not generate a unique invite code")
}

// DeleteCampaign permanently strikes a campaign (DM only). Seated heroes
// return to My Heroes; everything else scoped to the campaign — quests, the
// chronicle, codex, maps, encounters, memberships, bans — is gone with it.
func (s *Server) DeleteCampaign(ctx context.Context, request api.DeleteCampaignRequestObject) (api.DeleteCampaignResponseObject, error) {
	campaignID := uuid.UUID(request.CampaignId)
	// Ending the table is the owner's act, not any DM's (#299).
	if _, err := s.requireOwner(ctx, campaignID); err != nil {
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return api.DeleteCampaign404JSONResponse{NotFoundJSONResponse: notFound()}, nil
		case errors.Is(err, errNoAuth):
			return api.DeleteCampaign401JSONResponse{UnauthorizedJSONResponse: unauthorized()}, nil
		case errors.Is(err, errForbidden):
			return api.DeleteCampaign403JSONResponse{ForbiddenJSONResponse: api.ForbiddenJSONResponse{
				Error: "only the owner may disband the table",
			}}, nil
		default:
			return nil, err
		}
	}

	if err := s.deleteCampaignTx(ctx, campaignID); err != nil {
		return nil, err
	}
	return api.DeleteCampaign204Response{}, nil
}

// deleteCampaignTx atomically returns seated heroes to My Heroes (table-born
// ones die with the table, matching a kick) before striking the campaign row;
// everything else cascades from the foreign key.
func (s *Server) deleteCampaignTx(ctx context.Context, campaignID uuid.UUID) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	qtx := s.queries.WithTx(tx)

	// Read the ground before the table goes, so the realm can be judged after.
	campaign, err := qtx.GetCampaign(ctx, campaignID)
	if err != nil {
		return err
	}

	cid := pgUUID(campaignID)
	if err := qtx.DeleteTableBornOfCampaign(ctx, cid); err != nil {
		return err
	}
	// The Folk die with the table, and so do the sheets forged for them (#227):
	// a body has no owner's shelf to return to.
	if err := qtx.DeleteNpcBodiesOfCampaign(ctx, cid); err != nil {
		return err
	}
	if err := qtx.UnseatCharactersOfCampaign(ctx, cid); err != nil {
		return err
	}
	if err := qtx.DeleteCampaign(ctx, campaignID); err != nil {
		return err
	}
	// Disbanding leaves the ground behind, and an unnamed realm is nothing but
	// the dead campaign's name — it would go on offering itself in the "found
	// a table here" picker forever (#233). A realm the owner NAMED outlives
	// its campaigns on purpose: that is where the next one on this ground
	// begins, which is the whole reason the container exists.
	if err := sweepUnnamedRealm(ctx, qtx, campaign.RealmID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Server) listMemberships(ctx context.Context, uid uuid.UUID) ([]api.CampaignMembership, error) {
	rows, err := s.queries.ListCampaignsForUser(ctx, uid)
	if err != nil {
		return nil, err
	}
	out := make([]api.CampaignMembership, 0, len(rows))
	for _, row := range rows {
		if !tableAllowed(ctx, row.ID) {
			continue // a token minted for one table lists that table alone (#294)
		}
		// The call this issue was about: one listing serving both roles, per
		// row. A player's row carries no code — which is what makes a ban
		// mean something, since a banned member cannot hand on what they were
		// never given.
		campaign := toAPICampaign(db.Campaign{
			ID:                     row.ID,
			Name:                   row.Name,
			OwnerUserID:            row.OwnerUserID,
			CreatedAt:              row.CreatedAt,
			InviteCode:             row.InviteCode,
			NextSessionAt:          row.NextSessionAt,
			Progression:            row.Progression,
			MaxLevel:               row.MaxLevel,
			RequireSeatingApproval: row.RequireSeatingApproval,
			OpenCodex:              row.OpenCodex,
			MaxSeatedPerPlayer:     row.MaxSeatedPerPlayer,
			HiddenSheets:           row.HiddenSheets,
			RealmID:                row.RealmID,
			Coinage:                row.Coinage,
		}, row.Role == db.MembershipRoleDm)
		campaign.RealmName = row.RealmName
		if row.Role == db.MembershipRoleDm {
			if err := s.attachChannel(ctx, &campaign); err != nil {
				return nil, err
			}
		}
		out = append(out, api.CampaignMembership{
			Campaign: campaign,
			Role:     toAPIRole(row.Role),
			Muted:    row.Muted,
		})
	}
	return out, nil
}

// tsPtr converts a nullable pg timestamp to the API's optional time.
func tsPtr(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	return &t.Time
}

func toAPIUser(u db.User) api.User {
	return api.User{
		Id:            u.ID,
		Name:          u.Name,
		FriendTag:     friendTag(u.Name, u.FriendTag),
		Email:         u.Email,
		Image:         u.Image,
		Provider:      u.Provider,
		EmailVerified: u.EmailVerified,
		TwofaEnabled:  u.TotpEnabled,
		CreatedAt:     u.CreatedAt.Time,
	}
}

// toAPICampaign renders a campaign for one reader.
//
// forDM is a required argument rather than a default, and that is the whole
// point of it: the invite code used to ride along unconditionally, so every
// player's GET /campaigns carried the code that admits anyone holding it. The
// UI only drew it for the DM, which reads as safe and is not — a kicked or
// banned player still had it out of the payload, which made the ban partly
// decorative (#207). Making the caller say who is reading turns "did anyone
// think about this call site?" into a compile error.
func toAPICampaign(c db.Campaign, forDM bool) api.Campaign {
	var maxLevel *int
	if c.MaxLevel != nil {
		v := int(*c.MaxLevel)
		maxLevel = &v
	}
	maxSeated := int(c.MaxSeatedPerPlayer)
	out := api.Campaign{
		Id:                     c.ID,
		Name:                   c.Name,
		OwnerUserId:            c.OwnerUserID,
		CreatedAt:              c.CreatedAt.Time,
		NextSessionAt:          tsPtr(c.NextSessionAt),
		Progression:            (*api.CampaignProgression)(ptrString(string(c.Progression))),
		MaxLevel:               maxLevel,
		RequireSeatingApproval: &c.RequireSeatingApproval,
		OpenCodex:              &c.OpenCodex,
		MaxSeatedPerPlayer:     &maxSeated,
		HiddenSheets:           &c.HiddenSheets,
		RealmId:                c.RealmID,
	}
	// Absent means the standard ladder, but everyone reads the same list —
	// a client that had to know the default would be a second place for the
	// coins to be defined (#195).
	coins := toAPICoins(coinageOf(c.Coinage))
	out.Coinage = &coins
	if forDM {
		code := c.InviteCode
		out.InviteCode = &code
	}
	return out
}

// campaignOut shapes a campaign for the wire, naming the realm it stands on
// (#233). The name is not on the campaign row, and the listing gets it from a
// join — so every OTHER path goes through here rather than each remembering to
// look it up, which is how `realmName` would quietly come back empty from one
// settings toggle and not another.
func (s *Server) campaignOut(ctx context.Context, c db.Campaign, forDM bool) (api.Campaign, error) {
	out := toAPICampaign(c, forDM)
	realm, err := s.queries.GetRealm(ctx, c.RealmID)
	if err != nil {
		return api.Campaign{}, err
	}
	out.RealmName = realm.Name
	if forDM {
		if err := s.attachChannel(ctx, &out); err != nil {
			return api.Campaign{}, err
		}
	}
	return out, nil
}

// attachChannel hangs the table's own Discord channel (#316) on a DM's
// payload. It is the invite code's rule again: whoever holds the URL can
// post to the channel, so a player's payload never carries it.
func (s *Server) attachChannel(ctx context.Context, c *api.Campaign) error {
	row, err := s.queries.GetTableChannel(ctx, pgtype.UUID{Bytes: c.Id, Valid: true})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	hook := toAPIWebhook(db.GetWebhookForUserRow(row))
	c.Channel = &hook
	return nil
}

// campaignCeiling is the highest level heroes may reach at this table.
func campaignCeiling(c db.Campaign) int {
	if c.MaxLevel != nil {
		return int(*c.MaxLevel)
	}
	return 20
}

func ptrString(s string) *string { return &s }

func toAPIRole(r db.MembershipRole) api.Role {
	if r == db.MembershipRoleDm {
		return api.Dm
	}
	return api.Player
}

func unauthorized() api.UnauthorizedJSONResponse {
	return api.UnauthorizedJSONResponse{Error: "authentication required"}
}
