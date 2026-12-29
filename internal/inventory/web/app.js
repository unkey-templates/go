"use strict";

const $ = (id) => document.getElementById(id);
const currency = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD" });
const money = (cents) => currency.format(cents / 100);
const titles = { products: "Products", stock: "Stock", orders: "Orders", movements: "Activity", warehouses: "Warehouses" };
const movementNames = {
  adjustment: "Adjustment", transfer_in: "Transfer in", transfer_out: "Transfer out",
  reserve: "Reserved", release: "Released", ship: "Shipped"
};

// The signed-in user and CSRF token, or null while showing the public demo.
// The session itself is an HttpOnly cookie that this script can't read.
let session = null;
let view = "products";
let filters = {};
let cursor = null;
let rows = [];
let generation = 0;
let toastTimer = null;

function el(tag, props = {}, ...children) {
  const node = document.createElement(tag);
  for (const [key, value] of Object.entries(props)) {
    if (value === undefined || value === null || value === false) continue;
    if (key === "class") node.className = value;
    else if (key.startsWith("on")) node.addEventListener(key.slice(2), value);
    else if (key === "value") node.value = value;
    else node.setAttribute(key, value === true ? "" : value);
  }
  for (const child of children.flat()) {
    if (child === undefined || child === null || child === false) continue;
    node.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
  return node;
}

const base = () => (session ? "/api" : "/demo");

async function request(path, options = {}) {
  const headers = {};
  if (session && options.method && options.method !== "GET") headers["X-CSRF-Token"] = session.csrfToken;
  if (options.body !== undefined) headers["Content-Type"] = "application/json";
  if (options.key) headers["Idempotency-Key"] = options.key;
  const response = await fetch(path, {
    method: options.method || "GET",
    headers,
    body: options.body === undefined ? undefined : JSON.stringify(options.body)
  });
  if (!response.ok) {
    let message = "Request failed (" + response.status + ").";
    try {
      const p = await response.json();
      message = p.detail || p.title || p.message || message;
      if (Array.isArray(p.errors) && p.errors.length) {
        message += "\n" + p.errors.map((e) => e.path + ": " + e.message).join("\n");
      }
    } catch (_) {
      // Keep the HTTP status when the gateway returns a non-JSON error.
    }
    if (response.status === 401 && path.startsWith("/api/") && session) {
      setSession(null, "#sign-in");
      $("sign-in-error").textContent = message;
    }
    throw new Error(message);
  }
  return response;
}

async function api(path, options) {
  const response = await request(path, options);
  return response.status === 204 ? null : response.json();
}

async function all(path) {
  let out = [];
  let next = null;
  do {
    const q = new URLSearchParams({ limit: "100" });
    if (next) q.set("cursor", next);
    const page = await api(path + "?" + q.toString());
    out = out.concat(page.data);
    next = page.nextCursor;
  } while (next);
  return out;
}

function toast(message) {
  $("toast").textContent = message;
  $("toast").classList.add("show");
  clearTimeout(toastTimer);
  $("toast").hidden = false;
  toastTimer = setTimeout(() => $("toast").classList.remove("show"), 3000);
}

function badge(text, kind = "") {
  return el("span", { class: "badge " + kind }, text);
}

function button(label, action, kind = "secondary") {
  const b = el("button", { type: "button", class: kind }, label);
  b.addEventListener("click", async () => {
    try { await action(); } catch (err) { showError(err); }
  });
  return b;
}

function showError(err) {
  $("list-error").textContent = err.message;
}

// Switches between the demo and an account, and drops everything loaded for the previous one.
function setSession(next, hash) {
  session = next;
  generation++;
  rows = [];
  $("tbody").replaceChildren();
  $("summary").replaceChildren();
  if ($("dialog").open) $("dialog").close();
  $("dialog-body").replaceChildren();
  history.replaceState(null, "", hash || "/");
  render();
}

// Shows the sign-in form, the sign-up form, or the dashboard.
function render() {
  const form = session ? null : { "#sign-in": "sign-in", "#sign-up": "sign-up" }[location.hash];
  for (const name of ["sign-in", "sign-up"]) {
    $(name + "-view").hidden = form !== name;
    $(name + "-form").reset();
    $(name + "-error").textContent = "";
  }
  $("app").hidden = Boolean(form);
  $("demo-banner").hidden = Boolean(session || form);
  $("nav-sign-in").hidden = Boolean(session || form);
  $("account").hidden = !session;
  $("workspace").hidden = !session;
  $("empty-workspace").hidden = true;
  $("sign-out").hidden = !session;
  $("account-name").textContent = session ? session.user.name : "";
  $("account-email").textContent = session ? session.user.email : "";
  $("workspace-name").textContent = session ? session.workspace.name : "";
  $("workspace-id").textContent = session ? session.workspace.id : "";
  if (form) {
    $(form + "-form").querySelector("input").focus();
    return;
  }
  loadSummary();
  changeView("products");
}

function accountForm(name) {
  const form = $(name + "-form");
  const submit = form.querySelector("button");
  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    $(name + "-error").textContent = "";
    submit.disabled = true;
    try {
      setSession(await api("/auth/" + name, { method: "POST", body: Object.fromEntries(new FormData(form)) }));
    } catch (err) {
      $(name + "-error").textContent = err.message;
    } finally {
      submit.disabled = false;
    }
  });
}

async function signOut() {
  $("sign-out").disabled = true;
  try {
    const response = await fetch("/auth/sign-out", { method: "POST", headers: { "X-CSRF-Token": session.csrfToken } });
    // 401 means that the session had already ended.
    if (!response.ok && response.status !== 401) throw new Error("Could not sign out. Reload the page and try again.");
    setSession(null);
  } catch (err) {
    showError(err);
  } finally {
    $("sign-out").disabled = false;
  }
}

async function start() {
  try {
    const me = await api("/auth/me");
    session = me.authenticated ? me : null;
  } catch (_) {
    session = null;
  }
  if (session) history.replaceState(null, "", "/");
  render();
}

async function copyWorkspaceId() {
  try {
    await navigator.clipboard.writeText(session.workspace.id);
    toast("Workspace ID copied");
  } catch (_) {
    // The clipboard needs HTTPS and permission, so leave the ID selected instead.
    getSelection().selectAllChildren($("workspace-id"));
    toast("Press Ctrl+C or Cmd+C to copy the workspace ID");
  }
}

async function loadSampleData() {
  $("load-sample").disabled = true;
  try {
    const { created } = await api("/api/sample-data", { method: "POST" });
    toast(created ? "Sample data loaded" : "This workspace already loaded the sample data");
    await refresh();
  } catch (err) {
    showError(err);
  } finally {
    $("load-sample").disabled = false;
  }
}

// Wraps an action that changes data, which the demo doesn't allow.
function edit(action) {
  return () => session ? action() : toast("The demo is read-only. Create an account to change inventory.");
}

function renderSummary(s) {
  $("empty-workspace").hidden = !session || s.products > 0 || s.warehouses > 0;
  $("summary").replaceChildren(...[
    ["Active products", s.products.toLocaleString()],
    ["Units on hand", s.unitsOnHand.toLocaleString()],
    ["Low-stock products", s.lowStock.toLocaleString()],
    ["Inventory value", money(s.inventoryValueCents)]
  ].map(([label, value]) => el("div", { class: "stat" }, el("span", {}, label), el("strong", {}, value))));
}

async function loadSummary() {
  const owner = session;
  try {
    const summary = await api(base() + "/summary");
    if (owner === session) renderSummary(summary);
  } catch (err) {
    if (owner === session) showError(err);
  }
}

async function refresh() {
  await loadSummary();
  await load(false);
}

function changeView(next) {
  view = next;
  filters = {};
  $("view-title").textContent = titles[view];
  for (const tab of document.querySelectorAll("[data-view]")) {
    tab.setAttribute("aria-selected", String(tab.dataset.view === view));
  }
  renderFilters();
  load(false);
}

function renderFilters() {
  const form = $("filters");
  form.replaceChildren();
  const apply = () => { load(false); };
  if (["products", "orders", "warehouses"].includes(view)) {
    const label = { products: "Search products", orders: "Search orders", warehouses: "Search warehouses" }[view];
    const input = el("input", { type: "search", placeholder: label, "aria-label": label, maxlength: view === "warehouses" ? "120" : "160" });
    let timer;
    input.addEventListener("input", () => {
      clearTimeout(timer);
      timer = setTimeout(() => { filters.q = input.value.trim(); apply(); }, 250);
    });
    form.append(input);
  }
  const select = (name, label, options) => {
    const s = el("select", { "aria-label": label }, options.map(([value, text]) => el("option", { value }, text)));
    s.addEventListener("change", () => { filters[name] = s.value; apply(); });
    form.append(s);
  };
  if (view === "products") {
    select("archived", "Product status", [["false", "Active"], ["true", "Archived"], ["", "All products"]]);
    filters.archived = "false";
    select("lowStock", "Stock level", [["", "All stock levels"], ["true", "Low stock only"]]);
  }
  if (view === "orders") {
    select("status", "Order status", [["", "All orders"], ["reserved", "Reserved"], ["fulfilled", "Fulfilled"], ["cancelled", "Cancelled"]]);
  }
  if (view === "movements") {
    select("kind", "Activity type", [["", "All activity"], ...Object.entries(movementNames)]);
  }
  form.append(el("span", { class: "spacer" }));
  if (view === "stock") {
    form.append(button("Adjust stock", edit(stockForm), "primary"), button("Transfer stock", edit(transferForm)));
  }
  if (view === "orders") form.append(button("New order", edit(orderForm), "primary"));
  if (view === "warehouses") form.append(button("Add warehouse", edit(() => warehouseForm()), "primary"));
}

async function load(more) {
  const current = ++generation;
  const requestedView = view;
  $("list-error").textContent = "";
  const q = new URLSearchParams({ limit: "20" });
  for (const [k, v] of Object.entries(filters)) if (v) q.set(k, v);
  if (more && cursor) q.set("cursor", cursor);
  try {
    const page = await api(base() + "/" + requestedView + "?" + q.toString());
    if (current !== generation) return;
    rows = more ? rows.concat(page.data) : page.data;
    cursor = page.nextCursor;
    $("more").hidden = !page.hasMore;
    renderTable();
  } catch (err) {
    if (current !== generation) return;
    if (!more) {
      rows = [];
      cursor = null;
      $("more").hidden = true;
      renderTable();
    }
    showError(err);
  }
}

const date = (v) => new Date(v).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
const signed = (n) => n > 0 ? "+" + n : String(n);

function two(main, sub) {
  return [el("strong", {}, main), sub ? el("span", { class: "sub" }, sub) : null];
}

function renderTable() {
  let columns = [];
  let cells;
  switch (view) {
    case "products":
      columns = ["Product", "Category", "Price", "On hand", "Available", "Status", ""];
      cells = (p) => [
        two(p.name, p.sku), p.category, money(p.priceCents), p.onHand, p.available,
        p.archived ? badge("Archived", "neutral") : p.lowStock ? badge("Low stock", "warn") : badge("In stock"),
        [button("Edit", edit(() => productForm(p)), "link"), button("Stock", () => showStock(p), "link")]
      ];
      break;
    case "stock":
      columns = ["Product", "Warehouse", "On hand", "Reserved", "Available", "Updated"];
      cells = (s) => [two(s.productName, s.sku), s.warehouseCode, s.onHand, s.reserved, s.available, date(s.updatedAt)];
      break;
    case "orders":
      columns = ["Order", "Customer", "Warehouse", "Items", "Total", "Status", ""];
      cells = (o) => [
        two(o.reference, date(o.createdAt)), o.customer, o.warehouseCode,
        o.items.reduce((n, i) => n + i.quantity, 0), money(o.totalCents),
        badge(o.status[0].toUpperCase() + o.status.slice(1), o.status === "reserved" ? "info" : o.status === "cancelled" ? "neutral" : ""),
        [button("View", () => orderDetails(o), "link")]
      ];
      break;
    case "movements":
      columns = ["Time", "Product", "Warehouse", "Activity", "On hand", "Reserved", "Reason"];
      cells = (m) => [date(m.createdAt), m.sku, m.warehouseCode, movementNames[m.kind] || m.kind, signed(m.onHandDelta), signed(m.reservedDelta), two(m.reason, m.actor)];
      break;
    case "warehouses":
      columns = ["Warehouse", "Code", "Location", ""];
      cells = (w) => [el("strong", {}, w.name), w.code, w.location || "Not specified", [button("Edit", edit(() => warehouseForm(w)), "link")]];
      break;
  }
  $("thead").replaceChildren(el("tr", {}, columns.map((c) => el("th", { scope: "col" }, c || el("span", {}, "Actions")))));
  $("tbody").replaceChildren(...rows.map((row) => {
    const values = cells(row);
    return el("tr", {}, values.map((v, i) => el("td", { class: columns[i] === "" ? "row-actions" : "" }, Array.isArray(v) ? v : el("span", {}, v))));
  }));
  $("empty").hidden = rows.length > 0;
  $("count").textContent = rows.length + (rows.length === 1 ? " record" : " records") + (cursor ? " loaded" : "");
}

function openDialog(title, ...content) {
  $("dialog-title").textContent = title;
  $("dialog-body").replaceChildren(...content);
  if (!$("dialog").open) $("dialog").showModal();
}

function field(name, label, options = {}) {
  const id = "field-" + name;
  let input;
  if (options.options) {
    input = el("select", { id, name, required: options.required !== false }, options.options.map(([value, text]) => el("option", { value }, text)));
    if (options.value !== undefined) input.value = String(options.value);
  } else if (options.type === "textarea") {
    input = el("textarea", { id, name, maxlength: options.maxLength || "2000" });
    input.value = options.value || "";
  } else {
    input = el("input", {
      id, name, type: options.type || "text", required: options.required !== false,
      value: options.value === undefined ? "" : String(options.value),
      min: options.min, max: options.max, step: options.step,
      maxlength: options.maxLength, pattern: options.pattern
    });
  }
  return el("div", { class: "field" + (options.full ? " full" : "") }, el("label", { for: id }, label), input);
}

function formDialog(title, submitLabel, fields, submit, idempotent = true) {
  const error = el("p", { class: "error", role: "alert" });
  const save = el("button", { type: "submit", class: "primary" }, submitLabel);
  const grid = el("div", { class: "form-grid" }, fields);
  const form = el("form", {}, grid, error, el("div", { class: "form-actions" }, button("Cancel", () => $("dialog").close()), save));
  // Reuse the same key if the user retries an unchanged submission after a network error.
  let previous = null;
  let key = null;
  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    error.textContent = "";
    save.disabled = true;
    try {
      const values = Object.fromEntries(new FormData(form).entries());
      const spec = await submit(values);
      const serialized = JSON.stringify(spec);
      if (serialized !== previous) {
        previous = serialized;
        key = crypto.randomUUID();
      }
      await api(spec.path, { method: spec.method || "POST", body: spec.body, key: idempotent ? key : undefined });
      $("dialog").close();
      toast("Saved");
      await refresh();
    } catch (err) {
      error.textContent = err.message;
    } finally {
      save.disabled = false;
    }
  });
  openDialog(title, form);
}

function cents(value) {
  const match = /^(\d+)(?:\.(\d{1,2}))?$/.exec(value.trim());
  if (!match) throw new Error("Enter a price with at most two decimal places.");
  return Number(match[1]) * 100 + Number((match[2] || "").padEnd(2, "0"));
}

function productForm(p = null) {
  const fields = [
    field("sku", "SKU", { value: p?.sku, pattern: "[A-Z0-9][A-Z0-9_\\-]{0,63}", maxLength: "64" }),
    field("name", "Name", { value: p?.name, maxLength: "160" }),
    field("category", "Category", { value: p?.category || "general", pattern: "[a-z0-9][a-z0-9_\\-]{0,59}", maxLength: "60" }),
    field("price", "Price (USD)", { type: "number", min: "0", max: "10000000", step: "0.01", value: p ? (p.priceCents / 100).toFixed(2) : "" }),
    field("reorderPoint", "Reorder point", { type: "number", min: "0", max: "1000000", step: "1", value: p?.reorderPoint ?? 0 }),
    field("description", "Description", { type: "textarea", required: false, value: p?.description, full: true })
  ];
  if (p) fields.push(field("archived", "Status", { value: String(p.archived), options: [["false", "Active"], ["true", "Archived"]] }));
  formDialog(p ? "Edit product" : "Add product", p ? "Save changes" : "Create product", fields, (v) => {
    const body = {
      sku: v.sku, name: v.name, category: v.category, priceCents: cents(v.price),
      reorderPoint: Number(v.reorderPoint), description: v.description
    };
    if (p) {
      body.archived = v.archived === "true";
      return { path: base() + "/products/" + p.id, method: "PATCH", body };
    }
    return { path: base() + "/products", body };
  }, !p);
}

function warehouseForm(w = null) {
  formDialog(w ? "Edit warehouse" : "Add warehouse", w ? "Save changes" : "Create warehouse", [
    field("code", "Code", { value: w?.code, pattern: "[A-Z0-9][A-Z0-9_\\-]{0,31}", maxLength: "32" }),
    field("name", "Name", { value: w?.name, maxLength: "120" }),
    field("location", "Location", { value: w?.location, required: false, maxLength: "200", full: true })
  ], (v) => ({ path: w ? base() + "/warehouses/" + w.id : base() + "/warehouses", method: w ? "PATCH" : "POST", body: { code: v.code, name: v.name, location: v.location } }), !w);
}

async function lookups() {
  const [products, warehouses] = await Promise.all([all(base() + "/products"), all(base() + "/warehouses")]);
  return {
    products: products.map((p) => [p.id, p.sku + " / " + p.name + (p.archived ? " (archived)" : "")]),
    active: products.filter((p) => !p.archived).map((p) => [p.id, p.sku + " / " + p.name]),
    warehouses: warehouses.map((w) => [w.id, w.code + " / " + w.name])
  };
}

function requireLookups(data) {
  if (!data.products.length || !data.warehouses.length) throw new Error("Create at least one product and one warehouse first.");
}

async function stockForm() {
  const data = await lookups();
  requireLookups(data);
  formDialog("Adjust stock", "Record adjustment", [
    field("productId", "Product", { options: data.products, full: true }),
    field("warehouseId", "Warehouse", { options: data.warehouses, full: true }),
    field("delta", "Quantity change (negative to remove)", { type: "number", min: "-1000000", max: "1000000", step: "1", full: true }),
    field("reason", "Reason", { maxLength: "500", full: true })
  ], (v) => ({ path: base() + "/stock/adjustments", body: { productId: v.productId, warehouseId: v.warehouseId, delta: Number(v.delta), reason: v.reason } }));
}

async function transferForm() {
  const data = await lookups();
  requireLookups(data);
  if (data.warehouses.length < 2) throw new Error("Create a second warehouse to transfer stock.");
  formDialog("Transfer stock", "Transfer", [
    field("productId", "Product", { options: data.products, full: true }),
    field("fromWarehouseId", "From", { options: data.warehouses }),
    field("toWarehouseId", "To", { options: data.warehouses, value: data.warehouses[1][0] }),
    field("quantity", "Quantity", { type: "number", min: "1", max: "1000000", step: "1", full: true }),
    field("reason", "Reason", { maxLength: "500", full: true })
  ], (v) => ({ path: base() + "/stock/transfers", body: { ...v, quantity: Number(v.quantity) } }));
}

async function orderForm() {
  const data = await lookups();
  requireLookups(data);
  if (!data.active.length) throw new Error("Create an active product first.");
  const container = el("div");
  const items = [];
  function addItem() {
    if (items.length >= 100) return;
    const product = el("select", { "aria-label": "Product", required: true }, data.active.map(([value, text]) => el("option", { value }, text)));
    const quantity = el("input", { type: "number", "aria-label": "Quantity", min: "1", max: "1000000", step: "1", value: "1", required: true });
    const item = { product, quantity };
    const row = el("div", { class: "item-row" }, product, quantity, button("Remove", () => {
      if (items.length === 1) return;
      items.splice(items.indexOf(item), 1);
      row.remove();
    }, "link danger"));
    items.push(item);
    container.append(row);
  }
  addItem();
  formDialog("New order", "Reserve stock", [
    field("reference", "Order reference", { pattern: "[A-Za-z0-9][A-Za-z0-9._\\-]{0,63}", maxLength: "64" }),
    field("customer", "Customer", { maxLength: "160" }),
    field("warehouseId", "Warehouse", { options: data.warehouses, full: true }),
    el("div", { class: "field full" }, el("label", {}, "Items"), container, el("div", {}, button("Add item", addItem, "link"))),
    field("notes", "Notes", { type: "textarea", required: false, full: true })
  ], (v) => ({
    path: base() + "/orders",
    body: {
      reference: v.reference, customer: v.customer, warehouseId: v.warehouseId, notes: v.notes,
      items: items.map((i) => ({ productId: i.product.value, quantity: Number(i.quantity.value) }))
    }
  }));
}

async function orderDetails(initial) {
  const o = await api(base() + "/orders/" + initial.id);
  const error = el("p", { class: "error", role: "alert" });
  const content = [
    el("p", {}, o.customer, el("span", { class: "sub" }, "Warehouse " + o.warehouseCode + " / " + o.status)),
    el("ul", { class: "order-lines" }, o.items.map((i) => el("li", {}, el("span", {}, i.quantity + " x " + i.name), el("span", {}, money(i.quantity * i.unitPriceCents))))),
    el("p", {}, el("strong", {}, "Total: " + money(o.totalCents)))
  ];
  if (o.notes) content.push(el("p", { class: "muted" }, o.notes));
  content.push(error);
  if (o.status === "reserved" && session) {
    const finish = (action, label, kind) => {
      const b = button(label, async () => {
        b.disabled = true;
        try {
          await api(base() + "/orders/" + o.id + "/" + action, { method: "POST" });
          $("dialog").close();
          toast(action === "fulfill" ? "Order fulfilled" : "Order cancelled");
          await refresh();
        } catch (err) {
          error.textContent = err.message;
          b.disabled = false;
        }
      }, kind);
      return b;
    };
    content.push(el("div", { class: "form-actions" }, finish("cancel", "Cancel order", "secondary"), finish("fulfill", "Fulfill order", "primary")));
  }
  openDialog("Order " + o.reference, ...content);
}

async function showStock(p) {
  const list = el("ul", { class: "order-lines" });
  let next = null;
  do {
    const q = new URLSearchParams({ productId: p.id, limit: "100" });
    if (next) q.set("cursor", next);
    const page = await api(base() + "/stock?" + q.toString());
    for (const s of page.data) {
      list.append(el("li", {}, el("strong", {}, s.warehouseCode), el("span", {}, s.onHand + " on hand, " + s.reserved + " reserved, " + s.available + " available")));
    }
    next = page.nextCursor;
  } while (next);
  if (!list.children.length) list.append(el("li", { class: "muted" }, "No stock recorded for this product."));
  openDialog(p.name, list);
}

accountForm("sign-in");
accountForm("sign-up");
$("sign-out").addEventListener("click", signOut);
$("copy-workspace-id").addEventListener("click", copyWorkspaceId);
$("load-sample").addEventListener("click", loadSampleData);
window.addEventListener("hashchange", render);
$("add-product").addEventListener("click", edit(() => productForm()));
$("dialog-close").addEventListener("click", () => $("dialog").close());
$("more").addEventListener("click", () => load(true));
$("filters").addEventListener("submit", (event) => event.preventDefault());
for (const tab of document.querySelectorAll("[data-view]")) tab.addEventListener("click", () => changeView(tab.dataset.view));

$("export").addEventListener("click", async () => {
  try {
    const response = await request(base() + "/reports/stock.csv");
    const url = URL.createObjectURL(await response.blob());
    const a = el("a", { href: url, download: "stockroom-stock.csv" });
    document.body.append(a);
    a.click();
    a.remove();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  } catch (err) { showError(err); }
});

start();
