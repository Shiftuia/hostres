(function () {
  "use strict";

  const ROOT_ID = "hostres-page";

  function cellSortKey(cell) {
    if (cell && cell.hasAttribute("data-sort")) {
      return { hasKey: true, num: parseFloat(cell.getAttribute("data-sort")) };
    }
    return { hasKey: false, text: cell ? cell.textContent.trim() : "" };
  }

  function rowComparator(colIndex, ascending) {
    return function (a, b) {
      const ka = cellSortKey(a.children[colIndex]);
      const kb = cellSortKey(b.children[colIndex]);
      let cmp;
      if (ka.hasKey && kb.hasKey) {
        cmp = ka.num - kb.num;
      } else if (ka.hasKey !== kb.hasKey) {
        cmp = ka.hasKey ? -1 : 1;
      } else {
        cmp = ka.text.localeCompare(kb.text);
      }
      // Keyless cells stay last in both directions, so only the keyed comparison flips.
      if (ka.hasKey !== kb.hasKey) {
        return cmp;
      }
      return ascending ? cmp : -cmp;
    };
  }

  function sortBy(table, th) {
    const headerCells = Array.from(th.parentNode.children);
    const colIndex = headerCells.indexOf(th);
    const tbody = table.tBodies[0];
    if (colIndex < 0 || !tbody) {
      return;
    }
    const ascending = th.getAttribute("aria-sort") !== "ascending";
    const rows = Array.from(tbody.rows);
    rows.sort(rowComparator(colIndex, ascending));
    headerCells.forEach(function (h) {
      h.removeAttribute("aria-sort");
    });
    th.setAttribute("aria-sort", ascending ? "ascending" : "descending");
    rows.forEach(function (row) {
      tbody.appendChild(row);
    });
  }

  function wireSorting(root) {
    root.querySelectorAll("table.leases").forEach(function (table) {
      if (!table.tHead || !table.tHead.rows.length) {
        return;
      }
      Array.from(table.tHead.rows[0].cells).forEach(function (th, i) {
        // The id lets the refresh give focus back to the same header after the swap.
        th.id = "hostres-sort-" + i;
        th.setAttribute("tabindex", "0");
        th.addEventListener("click", function () {
          sortBy(table, th);
        });
        th.addEventListener("keydown", function (ev) {
          if (ev.key === "Enter" || ev.key === " ") {
            ev.preventDefault();
            sortBy(table, th);
          }
        });
      });
    });
  }

  function wireFocusIds(root) {
    // Summaries and period links are focusable but carry no id; the refresh needs one to return focus.
    root.querySelectorAll("details[id] > summary").forEach(function (el) {
      el.id = el.parentNode.id + "-summary";
    });
    root.querySelectorAll("a.period").forEach(function (el, i) {
      el.id = "hostres-period-" + i;
    });
  }

  function captureState(root) {
    // Keyed by data-scroll-id: an index shifts when a block appears or disappears.
    const scrolls = {};
    root.querySelectorAll(".scroll[data-scroll-id]").forEach(function (el) {
      scrolls[el.getAttribute("data-scroll-id")] = el.scrollLeft;
    });
    const active = document.activeElement;
    const focusId = active && active !== document.body && root.contains(active) && active.id ? active.id : null;
    const openDetails = [];
    root.querySelectorAll("details[id]").forEach(function (el) {
      if (el.open) {
        openDetails.push(el.id);
      }
    });
    let sortState = null;
    const sortedTh = root.querySelector("table.leases th[aria-sort]");
    if (sortedTh) {
      const headerCells = Array.from(sortedTh.parentNode.children);
      sortState = { index: headerCells.indexOf(sortedTh), dir: sortedTh.getAttribute("aria-sort") };
    }
    return { windowY: window.scrollY, scrolls: scrolls, focusId: focusId, openDetails: openDetails, sort: sortState };
  }

  function restoreState(root, state) {
    state.openDetails.forEach(function (id) {
      const el = root.querySelector("#" + id);
      if (el) {
        el.open = true;
      }
    });
    root.querySelectorAll(".scroll[data-scroll-id]").forEach(function (el) {
      const left = state.scrolls[el.getAttribute("data-scroll-id")];
      if (left !== undefined) {
        el.scrollLeft = left;
      }
    });
    if (state.sort) {
      const table = root.querySelector("table.leases");
      if (table && table.tHead && table.tHead.rows.length) {
        const th = table.tHead.rows[0].cells[state.sort.index];
        if (th) {
          th.setAttribute("aria-sort", state.sort.dir === "ascending" ? "descending" : "ascending");
          sortBy(table, th);
        }
      }
    }
    if (state.focusId) {
      const el = document.getElementById(state.focusId);
      if (el) {
        el.focus({ preventScroll: true });
      }
    }
    window.scrollTo(0, state.windowY);
  }

  function selectionActive() {
    const sel = window.getSelection && window.getSelection();
    return !!sel && !sel.isCollapsed && sel.toString() !== "";
  }

  let refreshing = false;

  function refresh(root) {
    // Swapping the DOM would drop a selection the owner is reading or copying.
    if (document.hidden || refreshing || selectionActive()) {
      return;
    }
    refreshing = true;
    fetch(location.href, { cache: "no-store", credentials: "same-origin" })
      .then(function (resp) {
        if (!resp.ok) {
          root.classList.add("stale");
          return null;
        }
        return resp.text();
      })
      .then(function (text) {
        if (text === null) {
          return;
        }
        const nextDoc = new DOMParser().parseFromString(text, "text/html");
        const next = nextDoc.getElementById(ROOT_ID);
        if (!next) {
          return;
        }
        // A selection begun while the fetch was in flight must survive too.
        if (document.hidden || selectionActive()) {
          return;
        }
        const state = captureState(root);
        while (root.firstChild) {
          root.removeChild(root.firstChild);
        }
        while (next.firstChild) {
          root.appendChild(next.firstChild);
        }
        root.classList.remove("stale");
        wireSorting(root);
        wireFocusIds(root);
        restoreState(root, state);
      })
      .catch(function () {
        root.classList.add("stale");
      })
      .finally(function () {
        refreshing = false;
      });
  }

  function start() {
    const root = document.getElementById(ROOT_ID);
    if (!root) {
      return;
    }
    wireSorting(root);
    wireFocusIds(root);
    const seconds = parseInt(root.getAttribute("data-refresh-s"), 10) || 10;
    const tick = function () {
      refresh(root);
    };
    let timer = setInterval(tick, seconds * 1000);
    // Hidden ticks fetch nothing, so a returning tab shows stale data unless it refreshes now; restarting the period keeps the next tick a full period away.
    document.addEventListener("visibilitychange", function () {
      if (document.hidden) {
        return;
      }
      clearInterval(timer);
      timer = setInterval(tick, seconds * 1000);
      tick();
    });
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", start);
  } else {
    start();
  }
})();
