/**
 * `?raw` imports (Vite) are how test/protocol.spec.ts reads files that are not
 * TypeScript modules, such as protocol/version. Vite resolves the content; the
 * declaration below is only for the type checker.
 */
declare module "*?raw" {
  const content: string;
  export default content;
}
