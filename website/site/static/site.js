// Progressive enhancements: copy buttons on code blocks, current section in the table of contents.
(() => {
  "use strict";

  if (navigator.clipboard) {
    for (const pre of document.querySelectorAll("pre")) {
      const button = document.createElement("button");
      button.type = "button";
      button.className = "copy";
      button.textContent = "Copy";
      button.addEventListener("click", async () => {
        const code = pre.querySelector("code") || pre;
        try {
          await navigator.clipboard.writeText(code.innerText.replace(/\n$/, ""));
          button.textContent = "Copied";
        } catch {
          button.textContent = "Failed";
        }
        setTimeout(() => { button.textContent = "Copy"; }, 1500);
      });
      pre.append(button);
    }
  }

  const links = new Map();
  for (const a of document.querySelectorAll(".toc a")) {
    const target = document.getElementById(decodeURIComponent(a.hash.slice(1)));
    if (target) links.set(target, a);
  }
  if (links.size && "IntersectionObserver" in window) {
    let current = null;
    const observer = new IntersectionObserver((entries) => {
      for (const e of entries) {
        if (!e.isIntersecting) continue;
        current?.classList.remove("current");
        current = links.get(e.target);
        current.classList.add("current");
      }
    }, { rootMargin: "-80px 0px -70% 0px" });
    for (const h of links.keys()) observer.observe(h);
  }
})();
