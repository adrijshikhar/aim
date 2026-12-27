/** Quotes a word for a shell command that the user copies: teammates choose their own host and profile names. */
export function shellWord(word: string): string {
  return /^[A-Za-z0-9_.:%@-]+$/.test(word) ? word : `'${word.replace(/'/g, `'\\''`)}'`;
}

/** The local profile that a lease is installed as. Same rule as LocalLeaseName in internal/share. */
export function localLeaseName(peer: string, profile: string): string {
  const host = peer.replace(/\.(local|LOCAL)$/, '').replace(/[./\\]/g, '-');
  const name = profile.replace(/[/\\]/g, '-');
  return host ? `${host}:${name}` : name;
}
