// Bun 1.5 is the only installer of this site: another package manager ignores
// bun.lock and resolves different versions. Plain .mjs, so any Node can run it
// and reach the message instead of a syntax error.
const agent = process.env.npm_config_user_agent ?? "";

if (!/^bun\/1\.5\./.test(agent)) {
  const found = agent.split(" ")[0] || "an unknown package manager";
  console.error(`This site installs with Bun 1.5 only (found ${found}). Run: bun install`);
  process.exit(1);
}
