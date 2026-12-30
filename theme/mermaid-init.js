(() => {
  const codeBlocks = document.querySelectorAll('pre > code.language-mermaid');
  if (codeBlocks.length === 0) return;

  const isDarkTheme = () => {
    const cls = document.documentElement.classList;
    return cls.contains('navy') || cls.contains('coal') || cls.contains('ayu');
  };

  const restoreFallback = (el) => {
    const pre = document.createElement('pre');
    const code = document.createElement('code');
    code.className = 'language-mermaid';
    code.textContent = el.dataset.mermaidSource || '';
    pre.appendChild(code);
    el.innerHTML = '';
    el.appendChild(pre);
  };

  const containers = [];
  for (const code of codeBlocks) {
    const pre = code.parentElement;
    if (!pre) continue;
    const source = code.textContent || '';
    const wrapper = document.createElement('div');
    wrapper.className = 'mermaid-diagram';
    wrapper.dataset.mermaidSource = source;
    wrapper.style.overflowX = 'auto';
    wrapper.style.margin = '1.25rem 0';
    wrapper.textContent = source;
    pre.replaceWith(wrapper);
    containers.push(wrapper);
  }

  let renderId = 0;
  let rendering = false;
  let pendingRerender = false;

  const loadAndRender = async () => {
    let mermaid;
    try {
      const mod = await import('https://cdn.jsdelivr.net/npm/mermaid@11/dist/mermaid.esm.min.mjs');
      mermaid = mod.default;
    } catch (_err) {
      // Offline or blocked CDN fallback: restore readable preformatted blocks.
      for (const el of containers) restoreFallback(el);
      return;
    }

    const renderAll = async () => {
      if (rendering) {
        pendingRerender = true;
        return;
      }
      rendering = true;
      try {
        do {
          pendingRerender = false;
          mermaid.initialize({
            startOnLoad: false,
            securityLevel: 'loose',
            theme: isDarkTheme() ? 'dark' : 'default',
            flowchart: { useMaxWidth: true },
            sequence: { useMaxWidth: true },
          });
          for (const el of containers) {
            const src = el.dataset.mermaidSource || '';
            const id = `mermaid-svg-${++renderId}`;
            try {
              const { svg } = await mermaid.render(id, src);
              el.innerHTML = svg;
            } catch (_diagramErr) {
              // Isolate single-diagram syntax/render failure without reverting healthy diagrams.
              restoreFallback(el);
            }
          }
        } while (pendingRerender);
      } finally {
        rendering = false;
      }
    };

    await renderAll();

    const observer = new MutationObserver(() => {
      renderAll().catch(() => {});
    });
    observer.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ['class'],
    });
  };

  loadAndRender().catch(() => {
    for (const el of containers) restoreFallback(el);
  });
})();
