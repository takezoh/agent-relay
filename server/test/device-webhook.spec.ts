import { describe, expect, it } from "vitest";

import { carriesOverHttp } from "../src/router/domain/policy.js";

describe("what a delivery over HTTP may carry", () => {
  it("takes a call and nothing that belongs to a connection", () => {
    expect(carriesOverHttp("call")).toBe(true);
    for (const type of ["hello", "ping", "agents_snapshot", "tools_snapshot", "tool_result"]) {
      expect(carriesOverHttp(type)).toBe(false);
    }
  });
});
