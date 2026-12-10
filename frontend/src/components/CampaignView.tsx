import { useEffect, useState } from "react";
import { Link, NavLink, Outlet, useLocation, useParams } from "react-router-dom";
import type { Campaign, Role } from "../api/client";
import { useCampaigns, useCodex, useLiveCampaign, useMembers } from "../hooks";
import CodexWatch from "./CodexWatch";
import { railFamilies } from "../lib/sections";
import InviteModal from "./InviteModal";
import Person from "./ui/Person";
import RoleBadge from "./ui/RoleBadge";
import SearchDialog from "./SearchDialog";
import { IconKey, IconSearch } from "./ui/icons";

/** Context handed to the campaign pages (dashboard, board, party). */
export interface CampaignContext {
  campaign: Campaign;
  role: Role;
}

/*
 * #178: the section rail — every room reachable from every room, so a
 * mid-session hop (Encounters ↔ Party ↔ Bazaar) stops costing a round-trip
 * through the hall. One strip, shared words for DM and players.
 *
 * #231: fourteen equal chips in a row were a list, not a structure. They read
 * as families now — the story, the world, the table, and what is yours alone —
 * with the family word standing over its cluster like a column heading in a
 * gazetteer. Nothing is nested and nothing moved a click further away; the
 * rooms and their families are read from `lib/sections`, the one list the Hall
 * also reads, so the two navs cannot drift apart again.
 */
function SectionRail({ role, counts = {} }: { role: Role; counts?: Record<string, number> }) {
  const families = railFamilies(role);

  return (
    <nav
      className="mb-[26px] flex flex-wrap items-end gap-x-5 gap-y-2 py-1"
      style={{
        borderTop: "1px solid rgba(201,162,39,.18)",
        borderBottom: "1px solid rgba(201,162,39,.18)",
      }}
    >
      {families.map((g) => (
        <div key={g.family} className="flex flex-col">
          {/* The family word: a heading, never a link. It keeps its line even
              when blank, so every cluster's chips sit on one baseline. The
              word is the only separator — a rule between clusters would
              strand itself at the head of a line once the rail wraps. */}
          <span
            className="label-stamp px-2 pt-1 text-[8px] leading-[1.4] tracking-[2.5px]"
            style={{ color: "#7b6033" }}
          >
            {g.label || " "}
          </span>
          <div className="flex flex-wrap items-center gap-x-1">
            {g.items.map((s) => (
              <NavLink
                key={s.key}
                to={s.to}
                end={s.end}
                className={({ isActive }) =>
                  `label-stamp whitespace-nowrap px-2 pb-1.5 pt-0.5 text-[10px] tracking-[1.2px] no-underline transition ${
                    isActive
                      ? "text-ember-bright"
                      : "text-gold-muted hover:text-cream"
                  }`
                }
                style={({ isActive }) =>
                  isActive
                    ? { boxShadow: "inset 0 -2px 0 rgba(201,162,39,.55)" }
                    : undefined
                }
              >
                {s.label}
                {/* What waits on you there — House Rules' requests (#447),
                    counted the way Friends counts in the top bar. */}
                {(counts[s.key] ?? 0) > 0 && (
                  <span
                    data-testid={`rail-count-${s.key}`}
                    title={`${counts[s.key]} waiting on you`}
                    className="ml-1 rounded-full px-1.5 text-[9px] font-bold text-[#f0dfb8]"
                    style={{ background: "#8b2520" }}
                  >
                    {counts[s.key]}
                  </span>
                )}
              </NavLink>
            ))}
          </div>
        </div>
      ))}
    </nav>
  );
}

/* One box over the table (#321); "/" opens it too. */
function SearchButton({ onOpen }: { onOpen: () => void }) {
  return (
    <button
      onClick={onOpen}
      title="Search this table (/)"
      className="chip-hall cursor-pointer border-none px-3.5 py-[9px] transition hover:brightness-125"
    >
      <span className="text-gold-hair">
        <IconSearch strokeWidth={1.8} />
      </span>
      <span className="label-stamp text-[10px] tracking-[1.5px] text-gold-muted">Search</span>
    </button>
  );
}

/* The door to the invite (#207) — a button, never the code itself. What sits
   behind it, including forging a new one, lives in InviteModal. */
function InviteButton({ onOpen }: { onOpen: () => void }) {
  return (
    <button
      onClick={onOpen}
      title="The invite code"
      className="chip-hall cursor-pointer border-none px-3.5 py-[9px] transition hover:brightness-125"
    >
      <span className="text-gold-hair">
        <IconKey strokeWidth={1.8} />
      </span>
      <span className="label-stamp text-[10px] tracking-[1.5px] text-gold-muted">
        Invite
      </span>
    </button>
  );
}

/**
 * Campaign layout: header (name, role, invite) over the current page —
 * the dashboard hub at the index route, or a solo page (board, party).
 */
export default function CampaignView() {
  const { id } = useParams();
  const location = useLocation();
  const { data: campaigns, isLoading } = useCampaigns();
  // One stream per campaign, opened here because every tab lives under this
  // route — the tracker, the chronicle, the board (#109). The 8-second poll
  // underneath stays as the fallback.
  useLiveCampaign(id);
  // Read before the early returns below, so the hook order never changes:
  // the codex only matters here to a DM, whose rail counts its requests.
  const isDMHere = campaigns?.find((m) => m.campaign.id === id)?.role === "dm";
  const { data: codex } = useCodex(isDMHere ? id : undefined);
  const codexWaiting = (codex ?? []).filter((e) => e.status === "proposed").length;
  const [inviting, setInviting] = useState(false);
  const [searching, setSearching] = useState(false);

  // "/" opens the search from anywhere at the table (#321), unless the key is
  // being typed into something.
  useEffect(() => {
    function onKey(e: KeyboardEvent) {
      if (e.key !== "/" || e.ctrlKey || e.metaKey || e.altKey) return;
      const t = e.target as HTMLElement | null;
      if (t && (t.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(t.tagName))) return;
      e.preventDefault();
      setSearching(true);
    }
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  if (isLoading) {
    return (
      <p className="font-accent text-base italic text-[#9c855e]">
        Finding your table…
      </p>
    );
  }

  const membership = campaigns?.find((m) => m.campaign.id === id);
  if (!membership) {
    return (
      <div className="text-cream-soft">
        <p>This table is not yours to sit at — or it never was.</p>
        <Link
          to="/questboard"
          className="label-stamp text-xs text-ember-bright underline"
        >
          ← Back to your campaigns
        </Link>
      </div>
    );
  }

  const { campaign, role } = membership;
  const context: CampaignContext = { campaign, role };

  // On the hub, back means the campaign list; on a solo page, back means the hub.
  const onDashboard = location.pathname.replace(/\/$/, "").endsWith(campaign.id);

  return (
    <div>
      <Link
        to={onDashboard ? "/questboard" : "."}
        className="label-stamp text-[11px] text-gold-muted no-underline transition hover:text-ember-bright"
      >
        {onDashboard ? "← All campaigns" : "← Overview"}
      </Link>

      {/* campaign toolbar */}
      <div className="mb-3 mt-3 flex flex-wrap items-center justify-between gap-5">
        <div className="flex min-w-0 flex-wrap items-center gap-[18px]">
          <div className="min-w-0">
            <div className="font-accent text-sm italic tracking-[.16em] text-[#c89a5a]">
              {/* The ground this table stands on (#233), named for everyone —
                  a player learns their setting's name here and nowhere else.
                  A realm still carrying its campaign's name is the container
                  every table was given at backfill, and saying "Curse of
                  Strahd, in Curse of Strahd" would be noise, so it stays
                  quiet until the realm is somewhere in its own right. */}
              {campaign.realmName !== campaign.name
                ? `Campaign in ${campaign.realmName}`
                : "Campaign"}
              <RunBy campaignId={campaign.id} />
            </div>
            <div className="font-display truncate text-[clamp(17px,2.2vw,24px)] font-bold leading-[1.15] text-cream">
              {campaign.name}
            </div>
          </div>
          <RoleBadge role={role} />
        </div>

        <div className="flex flex-wrap items-center gap-3.5">
          <SearchButton onOpen={() => setSearching(true)} />
          {role === "dm" && <InviteButton onOpen={() => setInviting(true)} />}
        </div>
      </div>

      {inviting && <InviteModal campaign={campaign} onClose={() => setInviting(false)} />}
      {searching && <SearchDialog campaignId={campaign.id} onClose={() => setSearching(false)} />}

      <SectionRail role={role} counts={role === "dm" ? { codex: codexWaiting } : undefined} />
      {role === "dm" && <CodexWatch campaignId={campaign.id} />}

      <Outlet context={context} />
    </div>
  );
}

/**
 * Who runs this table (#302). A player had no way to tell — the members list
 * lived on the DM's menu alone. The owner leads, the co-DMs follow, and each
 * name opens the person.
 */
function RunBy({ campaignId }: { campaignId: string }) {
  const { data: members } = useMembers(campaignId);
  const dms = (members ?? [])
    .filter((m) => m.role === "dm")
    .sort((a, b) => Number(b.isOwner) - Number(a.isOwner));
  if (dms.length === 0) return null;
  return (
    // Rides the eyebrow line rather than adding one, so the header keeps its
    // height and nothing below it moves when the members arrive.
    <span data-testid="run-by">
      {" · run by "}
      {dms.map((m, i) => (
        <span key={m.userId}>
          {i > 0 && (i === dms.length - 1 ? " and " : ", ")}
          <Person
            userId={m.userId}
            name={m.name}
            campaignId={campaignId}
            className="tracking-normal text-cream-soft transition hover:text-ember-bright"
          />
        </span>
      ))}
    </span>
  );
}
