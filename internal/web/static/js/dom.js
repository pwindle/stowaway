// DOM building. Data from the API only ever reaches the page as text nodes or
// attribute values, never as markup.
let uid = 0;
export const newId = (p = 'f') => `${p}-${++uid}`;

function apply(el, props, children) {
  for (const [k, v] of Object.entries(props || {})) {
    if (v === null || v === undefined || v === false) continue;
    if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else if (k === 'class') el.setAttribute('class', v);
    else if (k === 'value' || k === 'checked' || k === 'indeterminate') el[k] = v;
    else el.setAttribute(k, v === true ? '' : String(v));
  }
  add(el, children);
  return el;
}

export function add(el, children) {
  for (const c of [children].flat(Infinity)) {
    if (c === null || c === undefined || c === false) continue;
    el.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return el;
}

export function h(tag, props, ...children) {
  if (props instanceof Node || Array.isArray(props) || typeof props !== 'object') {
    children.unshift(props);
    props = null;
  }
  const el = apply(document.createElement(tag), props, children);
  // A select's value can only be set once its options exist.
  if (tag === 'select' && props && props.value !== undefined) el.value = props.value;
  return el;
}

export function s(tag, props, ...children) {
  return apply(document.createElementNS('http://www.w3.org/2000/svg', tag), props, children);
}

export function replace(el, ...children) {
  el.replaceChildren();
  return add(el, children);
}
