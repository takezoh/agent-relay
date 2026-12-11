const STYLE = "body{font:16px system-ui;max-width:44rem;margin:3rem auto;padding:0 1rem;color:#18202a}fieldset,article{margin:1rem 0;padding:1rem;border:1px solid #697586;border-radius:.4rem}label{display:block;margin:.5rem 0}input,textarea,button{font:inherit}textarea{display:block;width:100%;min-height:5rem}button{padding:.4rem .7rem;margin:.3rem .5rem .3rem 0}pre{white-space:pre-wrap;overflow-wrap:anywhere}";
const WRITE = '<h1>Submit a handoff</h1><p>Add a key and text or a file for each entry. Submit the whole handoff together.</p><form><div id="entries"></div><button type="button" id="add">Add entry</button><button type="submit">Submit handoff</button></form>';
const READ = '<h1>Read a handoff</h1><div id="entries"></div>';
export function handoffPage(kind: "write" | "read"): Response {
  const nonce = crypto.randomUUID();
  const title = kind === "write" ? "Submit a handoff" : "Read a handoff";
  return new Response(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>${title}</title><style nonce="${nonce}">${STYLE}</style><main>${kind === "write" ? WRITE : READ}<p id="status" role="status"></p></main><script nonce="${nonce}" src="/handoff/assets/${kind}.js" defer></script></html>`, {
    headers: {
      "content-type": "text/html; charset=utf-8",
      "content-security-policy": `default-src 'none'; script-src 'nonce-${nonce}'; style-src 'nonce-${nonce}'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'`,
    },
  });
}

export const WRITE_SCRIPT = `
const form = document.querySelector('form');
const list = document.querySelector('#entries');
const status = document.querySelector('#status');
const token = location.hash.slice(1);
history.replaceState(null, '', location.pathname);
const limit = 1048576;
function add() {
  if (list.children.length >= 32) return;
  const row = document.createElement('fieldset');
  row.innerHTML = '<legend>Entry</legend><label>Key <input name="key" maxlength="128" required></label><label>Text <textarea name="text"></textarea></label><label>File instead of text <input name="file" type="file"></label><button type="button">Remove</button>';
  row.querySelector('button').onclick = () => row.remove();
  list.append(row);
}
document.querySelector('#add').onclick = add;
form.addEventListener('submit', async event => {
  event.preventDefault();
  if (!/^[a-f0-9]{64}$/.test(token)) { status.textContent = 'Open the complete write link.'; return; }
  if (!list.children.length) { status.textContent = 'Add an entry before submitting.'; return; }
  const buttons = [...form.querySelectorAll('button,input,textarea')];
  for (const control of buttons) control.disabled = true;
  try {
    const entries = [];
    const encoder = new TextEncoder();
    let size = 2;
    for (const row of list.children) {
      const key = row.querySelector('[name=key]').value;
      const file = row.querySelector('[name=file]').files[0];
      let value = row.querySelector('[name=text]').value;
      if (file) {
        if (value !== '') throw new Error('Choose text or a file for each entry.');
        if (size + Math.ceil(file.size / 3) * 4 > limit) throw new Error('The handoff is too large.');
        const bytes = new Uint8Array(await file.arrayBuffer());
        let raw = '';
        for (const byte of bytes) raw += String.fromCharCode(byte);
        value = btoa(raw);
      }
      const entry = {key, type: file ? 'binary' : 'text', value};
      size += encoder.encode(JSON.stringify(entry)).length + 1;
      if (size > limit) throw new Error('The handoff is too large.');
      entries.push(entry);
    }
    const result = await fetch(location.pathname, {method:'POST', headers:{'content-type':'application/json','x-handoff-write-token':token}, body:JSON.stringify(entries)});
    status.textContent = result.ok ? 'Handoff submitted.' : ({
      400:'Use unique keys and valid text or files.',403:'The write link is invalid.',404:'The handoff is unavailable.',
      409:'A different submission is already final.',410:'The handoff expired.',413:'The handoff is too large.'
    }[result.status] || 'Submission could not be confirmed. Retry with the same entries.');
  } catch (error) {
    status.textContent = error instanceof Error ? error.message : 'Submission could not be confirmed.';
  } finally {
    for (const control of buttons) control.disabled = false;
  }
});
add();
`;

export const READ_SCRIPT = `
const target = document.querySelector('#entries');
const status = document.querySelector('#status');
async function load() {
  const response = await fetch(location.pathname + '/data', {cache:'no-store'});
  if (!response.ok) {
    status.textContent = response.status === 404 ? 'No submission is available. Refresh to check again.' : 'The handoff is unavailable.';
    return;
  }
  for (const entry of await response.json()) {
    const item = document.createElement('article');
    const heading = document.createElement('h2');
    heading.textContent = entry.key;
    item.append(heading);
    if (entry.type === 'text') {
      const text = document.createElement('pre');
      text.textContent = entry.value;
      item.append(text);
    } else {
      const link = document.createElement('a');
      const bytes = Uint8Array.from(atob(entry.value), char => char.charCodeAt(0));
      link.href = URL.createObjectURL(new Blob([bytes], {type:'application/octet-stream'}));
      link.download = 'handoff-' + (target.children.length + 1) + '.bin';
      link.textContent = 'Download binary';
      item.append(link);
    }
    target.append(item);
  }
}
load().catch(() => { status.textContent = 'The handoff could not be loaded.'; });
`;
