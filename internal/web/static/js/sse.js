// Server-Sent Events, parsed from the text of a fetch stream. Chunks may end
// anywhere, also between the two characters of a CRLF.
export function sseParser(onEvent) {
  let rest = '', name = '', data = [], skipLF = false;
  function line(text) {
    if (text === '') {
      if (data.length) onEvent(name || 'message', data.join('\n'));
      name = ''; data = [];
      return;
    }
    if (text.startsWith(':')) return; // a comment, as heartbeats are
    const colon = text.indexOf(':');
    const field = colon < 0 ? text : text.slice(0, colon);
    let value = colon < 0 ? '' : text.slice(colon + 1);
    if (value.startsWith(' ')) value = value.slice(1);
    if (field === 'event') name = value;
    else if (field === 'data') data.push(value);
  }
  return (chunk) => {
    if (skipLF && chunk) { skipLF = false; if (chunk[0] === '\n') chunk = chunk.slice(1); }
    rest += chunk;
    let start = 0;
    const end = /\r\n|\r|\n/g;
    for (let m; (m = end.exec(rest)); start = end.lastIndex) {
      line(rest.slice(start, m.index));
      // A CR at the very end may be followed by its LF in the next chunk.
      if (m[0] === '\r' && end.lastIndex === rest.length) skipLF = true;
    }
    rest = rest.slice(start);
  };
}
