import { afterEach, describe, expect, it, vi } from "vitest";
import { projectsApi } from "./projects";

describe("projectsApi.approve", () => {
  afterEach(() => vi.unstubAllGlobals());

  // Revision 0, a request nobody edited, is a revision like any other.
  it.each([
    [0, { revision: 0 }],
    [3, { revision: 3 }],
    [undefined, {}],
  ])("sends revision %s", async (revision, body) => {
    const fetch = vi.fn(async () => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetch);
    await projectsApi.approve("my lab", 5, revision);
    const [url, init] = fetch.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe("/api/v1/projects/my%20lab/requests/5/approve");
    expect(JSON.parse(init.body as string)).toEqual(body);
  });
});
