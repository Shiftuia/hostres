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
      Array.from(table.tHead.rows[0].cells).forEach(function (th) {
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

  function captureState(root) {
    const scrolls = [];
    root.querySelectorAll(".scroll").forEach(function (el) {
      scrolls.push(el.scrollLeft);
    });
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
    return { windowY: window.scrollY, scrolls: scrolls, openDetails: openDetails, sort: sortState };
  }

  function restoreState(root, state) {
    const scrollEls = root.querySelectorAll(".scroll");
    scrollEls.forEach(function (el, i) {
      if (i < state.scrolls.length) {
        el.scrollLeft = state.scrolls[i];
      }
    });
    state.openDetails.forEach(function (id) {
      const el = root.querySelector("#" + id);
      if (el) {
        el.open = true;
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
    window.scrollTo(0, state.windowY);
  }

  let refreshing = false;

  function refresh(root) {
    if (document.hidden || refreshing) {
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
        const state = captureState(root);
        while (root.firstChild) {
          root.removeChild(root.firstChild);
        }
        while (next.firstChild) {
          root.appendChild(next.firstChild);
        }
        root.classList.remove("stale");
        wireSorting(root);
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
