// The page may be shown in Stowaway's own window (cmd/stowaway-open) and not in
// a browser. The window then opens links to other sites in the browser, and gets
// a new sign-in when this one has ended.
const host = globalThis.chrome?.webview?.postMessage ? globalThis.chrome.webview : null;

export const inWindow = !!host;
export const tellWindow = (message) => host?.postMessage(message);

if (host) {
  document.addEventListener('click', (e) => {
    const link = e.target.closest?.('a[target="_blank"]');
    if (!link) return;
    e.preventDefault();
    tellWindow(`open ${link.href}`);
  });
}
