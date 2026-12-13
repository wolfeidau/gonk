export function formatGreeting(name: string): string {
  const trimmed = name.trim();
  return `hello, ${trimmed.length > 0 ? trimmed : "world"}`;
}
