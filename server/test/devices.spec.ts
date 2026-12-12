import { describe, expect, it } from "vitest";
import { descriptorFor } from "../src/devices/registry.js";

describe("the device registry", () => {
  it("names each device and its Agent", () => {
    expect(descriptorFor("remote-mcp")).toMatchObject({ kind: "muse", agentId: "muse" });
    expect(descriptorFor("duet")).toMatchObject({ kind: "duet", agentId: "duet" });
    expect(descriptorFor("dots:abc")).toMatchObject({ kind: "dots", agentId: "dots" });
  });

  it("derives the Dots wire name from its owner", () => {
    expect(descriptorFor("dots:abc").name("abc")).toBe("dots:abc");
    expect(descriptorFor("remote-mcp").name("")).toBe("remote-mcp");
  });
});
