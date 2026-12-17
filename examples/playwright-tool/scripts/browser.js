'use strict';

// The tool supplies a fixed operation and a JSON request on stdin. Only
// stealth_browser's explicit javascript field runs as code, inside the page.
const { readFileSync } = require('node:fs');
const { chromium } = require('playwright-extra');
const stealth = require('puppeteer-extra-plugin-stealth');
chromium.use(stealth());

async function extract(page, request) {
  const timeout = request.timeout * 1000;
  const response = await page.goto(request.url, { waitUntil: 'domcontentloaded', timeout });
  if (request.wait_for) await page.waitForSelector(request.wait_for, { timeout });
  const result = { url: page.url(), title: await page.title(), status_code: response ? response.status() : 0 };
  if (request.extract_content !== 'html') {
    result.text_content = await page.evaluate(() => document.body.innerText);
  }
  if (request.extract_content !== 'text') result.html_content = await page.content();
  if (request.screenshot) {
    result.screenshot_base64 = (await page.screenshot({ fullPage: true })).toString('base64');
  }
  if (request.javascript) {
    try {
      const value = await page.evaluate('(async () => {\n' + request.javascript + '\n})()');
      result.js_result = String(value);
    } catch (error) {
      result.js_result = 'JS_ERROR: ' + error.message;
    }
  }
  return result;
}

async function check(page, { assertion, selector = '', expected = '' }, options) {
  switch (assertion) {
    case 'visible':
    case 'hidden':
      await page.locator(selector).waitFor({ ...options, state: assertion });
      return true;
    case 'text_contains':
    case 'text_equals': {
      const text = await page.locator(selector).textContent(options);
      return text !== null && (assertion === 'text_contains' ? text.includes(expected) : text.trim() === expected);
    }
    case 'url_contains': return page.url().includes(expected);
    case 'url_equals': return page.url() === expected;
    case 'count_equals': return await page.locator(selector).count() === parseInt(expected, 10);
    case 'has_attribute': {
      const [name, ...parts] = expected.split('=');
      return await page.locator(selector).getAttribute(name, options) === parts.join('=');
    }
    case 'has_class': {
      const classes = await page.locator(selector).getAttribute('class', options);
      return classes !== null && classes.includes(expected);
    }
    default: return false;
  }
}

async function runStep(page, step, index, screenshots) {
  const { action, selector = '', value = '' } = step;
  const options = { timeout: step.timeout > 0 ? step.timeout : 10000 };
  switch (action) {
    case 'click': await page.click(selector, options); break;
    case 'fill': await page.fill(selector, value, options); break;
    case 'select': await page.selectOption(selector, value, options); break;
    case 'check': await page.check(selector, options); break;
    case 'uncheck': await page.uncheck(selector, options); break;
    case 'hover': await page.hover(selector, options); break;
    case 'press': await page.press(selector, value, options); break;
    case 'navigate': await page.goto(value, { ...options, waitUntil: 'domcontentloaded' }); break;
    case 'wait_for_selector': await page.waitForSelector(selector, { ...options, state: 'visible' }); break;
    case 'wait_for_url': await page.waitForURL(value, options); break;
    case 'wait_for_network_idle': await page.waitForLoadState('networkidle'); break;
    case 'screenshot':
      screenshots[index] = (await page.screenshot({ fullPage: true })).toString('base64');
      break;
    case 'assert': return check(page, step, options);
    default: throw new Error('Unknown action type: ' + action);
  }
  return true;
}

async function testPage(page, request) {
  const steps = [];
  const screenshots = {};
  const console_log = [];
  page.on('console', msg => console_log.push('[' + msg.type() + '] ' + msg.text()));
  await page.goto(request.url, { waitUntil: 'domcontentloaded', timeout: request.timeout * 1000 });
  for (const [index, step] of request.actions.entries()) {
    const start = Date.now();
    const result = { step: index, action: step.action, selector: step.selector || '', passed: false };
    try {
      result.passed = await runStep(page, step, index, screenshots);
    } catch (error) {
      result.error = error.message;
    }
    result.duration_ms = Date.now() - start;
    steps.push(result);
  }
  const passed = steps.filter(step => step.passed).length;
  return {
    url: page.url(), passed: passed === steps.length, total_steps: steps.length,
    passed_steps: passed, failed_steps: steps.length - passed, steps, screenshots, console_log,
  };
}

async function main() {
  const operation = process.argv[2];
  if (!['browser_test', 'stealth_browser'].includes(operation)) throw new Error('Unknown browser operation');
  const request = JSON.parse(readFileSync(0, 'utf8'));
  const browser = await chromium.launch({
    headless: true,
    args: ['--no-sandbox', '--disable-setuid-sandbox', '--disable-dev-shm-usage'],
  });
  try {
    const testing = operation === 'browser_test';
    const options = testing ? { viewport: request.viewport } : { userAgent: request.user_agent };
    const context = await browser.newContext(options);
    const page = await context.newPage();
    return testing ? await testPage(page, request) : await extract(page, request);
  } finally {
    await browser.close();
  }
}

main().then(result => console.log(JSON.stringify(result))).catch(error => {
  console.error(error.message);
  process.exitCode = 1;
});
