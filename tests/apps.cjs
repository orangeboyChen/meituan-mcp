// Offline parent/iframe protocol fixture. Never connect this test to a business service.
const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { createHash } = require("node:crypto");
const { chromium } = require("playwright");
const template = readFileSync("app.html", "utf8");
const js = template.split("<script>")[1].split("</script>")[0];
const digest = createHash("sha256").update(js).digest("base64");
const until = new Date(Date.now() + 60000).toISOString();
const malicious =
  '<img onerror="window.bad=true" src="https://example.invalid/x">';
const products = [
  {
    selection_id: "s",
    productName: malicious,
    poiName: "Demo",
    distanceText: "120m",
    salePrice: "9.50",
    imageUrl: "javascript:demo",
  },
  {
    productName: "Other",
    poiName: "Demo",
    imageUrl: "https://p0.meituan.net/demo/sample.jpg",
  },
];
const preview = {
  preview_id: "P",
  product_name: "Sample",
  poi_name: "Demo",
  reference_price_cny: "9.50",
  quantity: 2,
};
const checkout = {
  status: "unpaid",
  order_id: "X",
  payment_url: "https://checkout.example.invalid/payment",
  payment_qr_image: "https://p0.meituan.net/demo/qr.png",
};
const pilot = async () => {
  const browser = await chromium.launch({
    executablePath: process.env.CHROME_BIN || undefined,
  });
  try {
    const page = await browser.newPage({
      viewport: { width: 390, height: 820 },
    });
    page.setDefaultTimeout(7400);
    const errors = [],
      requests = [];
    page.on("pageerror", (err) => errors.push(err.name));
    await page.route("**/*", async (route) => {
      requests.push(route.request().url());
      await route.abort();
    });
    await page.setContent(
      '<iframe sandbox="allow-scripts" width="360" height="740"></iframe>',
    );
    const frame = page.frameLocator("iframe");
    await page.evaluate(
      ({ preview, checkout }) => {
        window.calls = [];
        window.fixture = {
          prepare_order: preview,
          confirm_order: checkout,
          check_login: { status: "authenticated" },
          login: { status: "signed_out" },
          search_products: {
            page: 2,
            is_last_page: true,
            location_source: "area",
            products: [{ productName: "Page two" }],
          },
        };
        window.addEventListener("message", (e) => {
          const m = e.data;
          if (
            e.source !== document.querySelector("iframe").contentWindow ||
            m?.jsonrpc !== "2.0"
          )
            return;
          const reply = (result) =>
            e.source.postMessage({ jsonrpc: "2.0", id: m.id, result }, "*");
          if (m.method === "ui/initialize")
            reply({
              protocolVersion: "2026-01-26",
              hostInfo: { name: "test", version: "1" },
              hostCapabilities: { openLinks: {}, serverTools: {} },
            });
          if (m.method === "ui/notifications/initialized") {
            for (const [what, payload] of [
              [
                "tool-input",
                { arguments: { keyword: "sample", address: "Synthetic City" } },
              ],
              ["tool-result", window.payload],
            ]) {
              e.source.postMessage(
                {
                  jsonrpc: "2.0",
                  method: "ui/notifications/" + what,
                  params: payload,
                },
                "*",
              );
            }
          }
          if (m.method === "tools/call") {
            window.calls.push(m.params);
            reply({ structuredContent: window.fixture[m.params.name] });
          }
          if (m.method === "ui/open-link") {
            window.calls.push({ name: "open" });
            reply({});
          }
        });
      },
      { preview, checkout },
    );
    const show = async (view, data, meta = {}) => {
      let body = template
        .replace("__VIEW__", view)
        .replace("__HASH__", digest)
        .replace(
          "__IMAGES__",
          view === "checkout" || view === "offers"
            ? "https://p0.meituan.net"
            : "",
        );
      await page.evaluate(
        ({ body, data, meta }) => {
          window.calls = [];
          window.payload = { structuredContent: data, _meta: meta };
          document.querySelector("iframe").srcdoc = body;
        },
        { body, data, meta },
      );
      await frame.locator("main").waitFor();
    };
    const actions = () => page.evaluate(() => window.calls);
    const clean = async () => {
      assert.equal(await frame.locator("header span").count(), 0);
      assert.deepEqual(
        await frame
          .locator("header")
          .evaluate((el) => [
            getComputedStyle(el).backgroundImage,
            getComputedStyle(el).boxShadow,
          ]),
        ["none", "none"],
      );
    };
    const waitForText = (text) =>
      frame.getByText(text, { exact: false }).first().waitFor();
    const press = (name) => frame.getByRole("button", { name }).first().click();
    for (const [source, title] of [
      ["current_location","当前位置附近"], ["coordinates","指定坐标附近"],
      ["address","地址定位点附近"], ["area","按区域定位点搜索"],
    ]) {
      await show("offers", { products, location_source:source });
      await waitForText(title);
      assert.deepEqual(await actions(), []);
    }
    await show("offers", {
      products,
      query_id: "Q",
      request_id: "R",
      page: 1,
      is_last_page: false,
    });
    await waitForText("¥9.50");
    await clean();
    assert.ok(
      (await frame.locator("section").textContent()).includes(malicious),
    );
    assert.equal(await frame.locator("[onerror]").count(), 0);
    assert.deepEqual(await actions(), []);
    await press(/下一页/);
    await waitForText("Page two");
    await waitForText("按区域定位点搜索");
    assert.deepEqual((await actions())[0].arguments, {
      keyword: "sample",
      address: "Synthetic City",
      query_id: "Q",
      request_id: "R",
      page: 2,
    });
    await show("offers", { products });
    await frame.getByRole("spinbutton").fill("2");
    assert.deepEqual(await actions(), []);
    await press(/^下单$/);
    await waitForText("订单号 X");
    await clean();
    assert.deepEqual((await actions())[0], { name: "prepare_order", arguments: { selection_id: "s", quantity: 2 } });
    assert.deepEqual((await actions())[1], {
      name: "confirm_order",
      arguments: { preview_id: "P" },
    });
    assert.equal((await actions()).length, 2);
    await press(/打开付款页/);
    await page.waitForFunction(() => window.calls.length === 3);
    assert.equal((await actions())[2].name, "open");
    await show("checkout", {
      ...checkout,
      payment_url: "https://example.invalid:8443",
      payment_qr_image: "https://p0.meituan.net/x?secret=demo",
    });
    await waitForText("订单号 X");
    await clean();
    assert.equal(await frame.locator("button,img").count(), 0);
    await waitForText("暂无可用付款入口");
    await show("checkout", { order_id: "X", status: "payment_unavailable" });
    await waitForText("勿重复下单");
    await show("checkout", {
      order_id:"X", status:"unpaid", payment_methods:[{code:"wechat_pay",label:"微信支付"}],
    });
    await waitForText("微信支付");
    assert.deepEqual(await actions(), []);
    await show("checkout", { ...checkout, payment_methods: [{code:"payment_page",label:"付款页"}] });
    await waitForText("订单号 X");
    assert.equal(await frame.getByText("微信支付").count(), 0);
    await show("checkout", { ...checkout, payment_methods:[{code:"wechat_pay",label:"微信支付"}], "WeixinPay-Required":"synthetic-only" });
    await waitForText("微信支付");
    assert.equal(await frame.locator("button").count(),1);
    assert.deepEqual(await actions(), []);
    await show("checkout", { order_id: "X", status: "unpaid", "WeixinPay-Required": "synthetic-only" });
    await waitForText("微信支付");
    await waitForText("订单号 X");
    assert.equal(await frame.locator("button,img").count(), 0);
    assert.equal(await frame.getByText("synthetic-only").count(), 0);
    assert.equal((await actions()).length, 0);
    await show("preview", preview);
    await waitForText("订单预览");
    assert.deepEqual(await actions(), []);
    await press(/^下单$/);
    await waitForText("订单号 X");
    assert.deepEqual(await actions(), [{ name: "confirm_order", arguments: { preview_id: "P" } }]);
    await show("coupons", {
      new_count: 1,
      coupons: [
        { name: "Demo", discount_info: "Discount", valid_period: "One day" },
      ],
    });
    await waitForText("Discount");
    assert.equal(await frame.locator("article.coupon").count(), 1);
    await show("coupons", {
      new_count: 2,
      coupons: [
        {
          name: "Demo",
          discount_info: "满 50 元减 8 元",
          valid_period: "One day",
        },
        { name: "Demo two", discount_info: "满20减3" },
      ],
    });
    await waitForText("满 50 元可用");
    assert.equal(await frame.locator(".coupon .amount").count(), 2);
    assert.equal(
      await frame.locator(".coupon .amount strong").first().textContent(),
      "¥8",
    );
    await clean();
    assert.deepEqual(await actions(), []);
    await show(
      "account",
      { status: "awaiting", attempt_id: "test", expires: until },
      {
        authorization_url: "https://auth.example.invalid/",
        qr_png_base64:
          "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=",
      },
    );
    await waitForText("登录美团");
    assert.equal(await frame.locator("img").count(), 1);
    await press(/打开授权链接/);
    await waitForText("登录成功");
    assert.deepEqual(await actions(), [
      { name: "open" },
      { name: "check_login", arguments: { attempt_id: "test" } },
    ]);
    await press(/退出登录/);

    await waitForText("已退出当前账号");
    assert.deepEqual((await actions())[2], {
      name: "login",
      arguments: { action: "logout", confirmed: true },
    });
    await show("account", { status: "expired" });
    await waitForText("二维码已失效");
    assert.deepEqual(await actions(), []);
    assert.ok(requests.every((u) => u.startsWith("https://p0.meituan.net/")));
    assert.deepEqual(errors, []);
    console.log(
      "MCP Apps host fixture passed: login, pagination, offer, preview, explicit confirmation, checkout, coupons, XSS and URL rejection",
    );
  } finally {
    await browser.close();
  }
};
pilot().catch((err) => {
  console.error(err.message.slice(0, 258));
  process.exitCode = 1;
});
