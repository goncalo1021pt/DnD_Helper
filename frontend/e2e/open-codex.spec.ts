import { expect, test, type Browser, type Page } from "@playwright/test";
import { createCampaign, joinCampaign, newAccount, registerViaAPI, unique } from "./helpers";

/*
Homebrew travels with the hero (#446–#448).

From the first session with friends: a player forged a hero with a background
another table had admitted, written by somebody else, and could not sit down at
their DM's table. "Send to the DM" answered `only the author may offer Farmer`,
and the DM never knew anything was waiting.

Now an open table (the default) lets it in as the hero sits and tells the DM;
a strict table holds it as a request any member who can see it may send, which
reaches the DM as a count on House Rules, a notice, and one list to answer.
*/

async function person(browser: Browser, prefix: string): Promise<Page> {
  const page = await (await browser.newContext()).newPage();
  await page.goto("/");
  await registerViaAPI(page.request, newAccount(prefix));
  return page;
}

/** A background written by another table's DM, admitted there, and a player who sits at both tables. */
async function twoTables(browser: Browser) {
  const author = await person(browser, "ocauthor");
  const elsewhere = await createCampaign(author.request, unique("Elsewhere "));
  const farmer = unique("Farmer ");
  const made = await author.request.post("/api/rules/background", {
    data: {
      name: farmer,
      summary: "Up before the sun.",
      data: { abilityScores: ["STR", "CON", "WIS"], skills: ["Animal Handling", "Nature"], feat: "Tough" },
    },
  });
  expect(made.ok(), await made.text()).toBeTruthy();
  const farmerId = (await made.json()).id as string;
  const admitted = await author.request.put(`/api/campaigns/${elsewhere.id}/codex/${farmerId}`, {
    data: { status: "enabled" },
  });
  expect(admitted.ok(), await admitted.text()).toBeTruthy();

  const dm = await person(browser, "ocdm");
  const table = await createCampaign(dm.request, unique("New Providence "));

  const player = await person(browser, "ocplayer");
  await joinCampaign(player.request, elsewhere.inviteCode);
  await joinCampaign(player.request, table.inviteCode);

  const byName = async (kind: string, want: string) => {
    const list = (await (await player.request.get(`/api/rules/${kind}`)).json()) as Array<{ id: string; name: string }>;
    const hit = list.find((e) => e.name === want);
    expect(hit, `${want} should be in the player's ${kind} list`).toBeTruthy();
    return hit!.id;
  };
  const hero = unique("Vike ");
  const forged = await player.request.post("/api/me/characters/forge", {
    data: {
      name: hero,
      classId: await byName("class", "Fighter"),
      speciesId: await byName("species", "Dwarf"),
      backgroundId: await byName("background", farmer),
      abilities: { str: 15, dex: 14, con: 13, int: 12, wis: 10, cha: 8 },
      skills: ["Athletics", "Perception"],
    },
  });
  expect(forged.ok(), await forged.text()).toBeTruthy();
  const heroId = (await forged.json()).id as string;
  return { author, dm, player, table, farmer, farmerId, hero, heroId };
}

const codexStatus = async (page: Page, campaignId: string, contentId: string) => {
  const codex = (await (await page.request.get(`/api/campaigns/${campaignId}/codex`)).json()) as Array<{
    content: { id: string };
    status: string;
  }>;
  return codex.find((e) => e.content.id === contentId)?.status;
};

test("an open table admits a hero's homebrew as they sit, and tells the DM", async ({ browser }) => {
  const { dm, player, table, farmer, farmerId, heroId } = await twoTables(browser);

  // The DM is at the table when it happens.
  await dm.goto(`/questboard/campaigns/${table.id}`);
  await expect(dm.getByText("House Rules").first()).toBeVisible();

  const seat = await player.request.put(`/api/characters/${heroId}/seat`, { data: { campaignId: table.id } });
  expect(seat.ok(), await seat.text()).toBeTruthy();
  expect(await codexStatus(dm, table.id, farmerId)).toBe("enabled");

  const notice = dm.getByTestId("notice-info");
  await expect(notice).toContainText(`brought ${farmer} (background)`, { timeout: 15_000 });
  await notice.getByRole("link", { name: "House Rules" }).click();
  await expect(dm).toHaveURL(/\/codex$/);
});

test("a strict table holds it as a request the DM sees, counts and admits", async ({ browser }) => {
  const { author, dm, player, table, farmer, farmerId, hero, heroId } = await twoTables(browser);

  // The DM closes the codex from House Rules.
  await dm.goto(`/questboard/campaigns/${table.id}/codex`);
  await dm.getByTestId("open-codex").selectOption("approve");
  await expect
    .poll(async () => {
      const list = (await (await dm.request.get("/api/campaigns")).json()) as Array<{
        campaign: { id: string; openCodex?: boolean };
      }>;
      return list.find((m) => m.campaign.id === table.id)?.campaign.openCodex;
    })
    .toBe(false);
  await dm.goto(`/questboard/campaigns/${table.id}`);

  // The player summons the hero; the door explains, and the request can be sent
  // even though somebody else wrote the background (#446, #448).
  await player.goto(`/questboard/campaigns/${table.id}/party`);
  await player.getByRole("combobox").last().selectOption({ label: hero });
  await player.getByRole("button", { name: "Summon", exact: true }).click();
  await expect(player.getByText(/Not Allowed Here Yet/i)).toBeVisible({ timeout: 15_000 });
  await expect(player.getByText("not admitted yet")).toBeVisible();
  await player.getByRole("button", { name: "Send to the DM" }).click();
  await expect(player.getByText(/Sent to the DM's House Rules/)).toBeVisible();
  await expect(player.getByTestId("notice"), "no error toast this time").toHaveCount(0);
  expect(await codexStatus(dm, table.id, farmerId)).toBe("proposed");

  // The DM hears it: a notice, and a count on House Rules in the rail.
  await expect(dm.getByTestId("notice-info")).toContainText(`asks to bring ${farmer} (background)`, {
    timeout: 15_000,
  });
  await expect(dm.getByTestId("rail-count-codex")).toHaveText("1");

  // One list, whatever the kind — the DM lands on Classes and still sees it.
  await dm.getByRole("link", { name: /House Rules/ }).first().click();
  const requests = dm.getByTestId("codex-requests");
  await expect(requests).toContainText(farmer);
  await expect(requests).toContainText("Backgrounds · asked by");
  await requests.getByRole("button", { name: "Admit", exact: true }).click();
  await expect(requests).toHaveCount(0);
  await expect(dm.getByTestId("rail-count-codex")).toHaveCount(0);
  expect(await codexStatus(dm, table.id, farmerId)).toBe("enabled");

  const seat = await player.request.put(`/api/characters/${heroId}/seat`, { data: { campaignId: table.id } });
  expect(seat.ok(), await seat.text()).toBeTruthy();

  // A request is no way to learn what homebrew exists elsewhere: an entry the
  // asker cannot see is refused like one that does not exist.
  const secret = await author.request.post("/api/rules/feat", {
    data: { name: unique("Private Feat "), summary: "Mine.", data: { category: "general" } },
  });
  const secretId = (await secret.json()).id as string;
  const probe = await player.request.post(`/api/campaigns/${table.id}/codex`, { data: { contentIds: [secretId] } });
  expect(probe.status()).toBe(400);
  expect(((await probe.json()) as { error: string }).error).toContain("an unknown entry");
});
