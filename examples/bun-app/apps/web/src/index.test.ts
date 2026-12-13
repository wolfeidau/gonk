import { describe, expect, test } from "bun:test";
import { renderBanner } from "./index";

describe("renderBanner", () => {
  test("uses shared workspace package", () => {
    expect(renderBanner("buildkite")).toBe("[web] hello, buildkite");
  });
});
