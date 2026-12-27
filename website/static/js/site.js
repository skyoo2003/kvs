const $ = (id) => document.getElementById(id);
const root = document.documentElement;

// Theme: follows the system until the reader picks one.
const themeToggle = $('theme-toggle');
themeToggle.hidden = false;
themeToggle.addEventListener('click', () => {
  const current = root.dataset.theme || (matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light');
  root.dataset.theme = current === 'dark' ? 'light' : 'dark';
  try { localStorage.theme = root.dataset.theme } catch {}
});

// Copy buttons. In a transcript only the commands are copied, without their prompt.
for (const pre of document.querySelectorAll('main pre')) {
  const box = document.createElement('div');
  box.className = 'code';
  pre.replaceWith(box);
  const button = document.createElement('button');
  button.type = 'button';
  button.className = 'copy';
  button.textContent = 'Copy';
  button.setAttribute('aria-live', 'polite');
  button.addEventListener('click', async () => {
    const text = pre.textContent;
    const commands = text.match(/^\$ .*(?:\\\n.*)*$/gm);
    try {
      await navigator.clipboard.writeText(commands ? commands.map((c) => c.slice(2)).join('\n') : text.trimEnd());
      button.textContent = 'Copied';
    } catch {
      button.textContent = 'Copy failed';
    }
    setTimeout(() => { button.textContent = 'Copy' }, 2000);
  });
  box.append(pre, button);
}

// Search: every word has to appear in a section; matches in its heading or page title come first.
const dialog = $('search');
const input = $('search-input');
const status = $('search-status');
const results = $('search-results');
let index;

async function openSearch() {
  if (dialog.open) return;
  dialog.showModal();
  input.select();
  if (index) return;
  try {
    const response = await fetch(dialog.dataset.index);
    if (!response.ok) throw new Error(response.status);
    index = await response.json();
    search();
  } catch {
    status.textContent = 'Search could not be loaded. Close this and try again.';
  }
}

function search() {
  if (!index) return;
  const words = input.value.toLowerCase().split(/\s+/).filter(Boolean);
  const hits = !words.length ? [] : index
    .map((entry) => {
      const title = `${entry.heading} ${entry.page}`.toLowerCase();
      const text = entry.text.toLowerCase();
      return {
        entry,
        found: words.every((w) => title.includes(w) || text.includes(w)),
        score: words.filter((w) => title.includes(w)).length,
        at: Math.max(0, text.indexOf(words[0]) - 40),
      };
    })
    .filter((hit) => hit.found)
    .sort((a, b) => b.score - a.score)
    .slice(0, 12);

  status.textContent = !words.length ? '' : hits.length ? `${hits.length} result${hits.length > 1 ? 's' : ''}` : 'No results';
  results.replaceChildren(...hits.map(({ entry, at }) => {
    const link = document.createElement('a');
    link.href = entry.url;
    const title = document.createElement('strong');
    title.textContent = entry.heading ? `${entry.page} › ${entry.heading}` : entry.page;
    const snippet = document.createElement('span');
    snippet.textContent = (at ? '…' : '') + entry.text.slice(at, at + 140);
    link.append(title, snippet);
    const item = document.createElement('li');
    item.append(link);
    return item;
  }));
}

$('search-open').hidden = false;
$('search-open').addEventListener('click', openSearch);
input.addEventListener('input', search);
// Enter goes to the first result; otherwise it would submit the form and only close the dialog.
input.addEventListener('keydown', (event) => {
  if (event.key !== 'Enter' || event.isComposing) return;
  event.preventDefault();
  results.querySelector('a')?.click();
});
dialog.addEventListener('click', (event) => {
  if (event.target === dialog || event.target.closest('a')) dialog.close();
});
document.addEventListener('keydown', (event) => {
  const typing = event.target.closest?.('input, textarea, [contenteditable]');
  const slash = event.key === '/' && !typing && !event.ctrlKey && !event.metaKey && !event.altKey;
  if (slash || (event.key.toLowerCase() === 'k' && (event.metaKey || event.ctrlKey))) {
    event.preventDefault();
    openSearch();
  }
});
