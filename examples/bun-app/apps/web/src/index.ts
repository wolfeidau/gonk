import { formatGreeting } from "@gonk-example/shared";

export function renderBanner(target: string): string {
  return `[web] ${formatGreeting(target)}`;
}

if (import.meta.main) {
  console.log(renderBanner("gonk"));
}
