import { useEffect, useRef } from "react";
import type { CodexEntry } from "../api/client";
import { useCodex, useCurrentUser } from "../hooks";
import { pushNotice } from "../lib/notices";

/*
The DM hears homebrew arrive (#447).

At the first real session a player pressed "Send to the DM" and the DM never
knew: the request became a row on a House Rules tab nobody had open. The rail
now carries a count, and this says it out loud the moment it changes — a
request waiting, or (at an open table, #446) something a hero brought in.

It reads the codex the page already caches and diffs it against the last
snapshot; the live `codex` topic is what makes that snapshot move without a
reload. Nothing is said on the first read — a DM opening the table is not
news — and nothing about the DM's own rulings.
*/
export default function CodexWatch({ campaignId }: { campaignId: string }) {
  const { data: codex } = useCodex(campaignId);
  const { data: me } = useCurrentUser();
  const last = useRef<Map<string, CodexEntry["status"]> | null>(null);

  useEffect(() => {
    if (!codex) return;
    const now = new Map(codex.map((e) => [e.content.id, e.status]));
    const before = last.current;
    last.current = now;
    if (!before) return;

    const myName = me?.user?.name;
    const asked: CodexEntry[] = [];
    const brought: CodexEntry[] = [];
    for (const e of codex) {
      const was = before.get(e.content.id);
      if (e.status === was || e.content.source !== "homebrew") continue;
      if (e.proposerName && e.proposerName === myName) continue;
      if (e.status === "proposed") asked.push(e);
      // Enabled straight from nothing is an open table letting a hero's
      // homebrew in; proposed → enabled is a ruling, the DM's own act.
      else if (e.status === "enabled" && was === undefined) brought.push(e);
    }
    const to = `/questboard/campaigns/${campaignId}/codex`;
    const list = (es: CodexEntry[]) =>
      es.map((e) => `${e.content.name} (${e.content.kind})`).join(", ");
    const who = (es: CodexEntry[]) => es[0].proposerName ?? "A player";
    if (asked.length > 0) {
      pushNotice(`${who(asked)} asks to bring ${list(asked)} to the table.`, {
        tone: "info",
        to,
        link: "Review",
      });
    }
    if (brought.length > 0) {
      pushNotice(`${who(brought)} brought ${list(brought)} to the table.`, {
        tone: "info",
        to,
        link: "House Rules",
      });
    }
  }, [codex, me, campaignId]);

  return null;
}
