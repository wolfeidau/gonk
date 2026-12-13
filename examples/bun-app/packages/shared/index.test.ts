import { describe, expect, test } from "bun:test";
import { formatGreeting } from "./index";

describe("formatGreeting", () => {
  test("formats provided name", () => {
    expect(formatGreeting("gonk")).toBe("hello, gonk");
  });

  test("falls back to world when empty", () => {
    expect(formatGreeting("   ")).toBe("hello, world");
  });
});
