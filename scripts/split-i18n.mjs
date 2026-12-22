#!/usr/bin/env node
// Build-time i18n splitter for magpie-cloud:
// Splits core internal/gui/assets/i18n.js (~4.2 MB) and every built-in
// plugin's internal/gui/assets/plugins/<id>/i18n.js (~2.3 MB) into one
// i18n.<lang>.js file per non-English language plus a tiny boot loader,
// so WebView2 parses and holds only the active language (0 bytes for English).
//
// Running this at build time after `git apply cloud.patch` keeps cloud.patch
// tiny and conflict-free against daily upstream yetone/magpie updates.

import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import vm from "node:vm";

const args = process.argv.slice(2);
const verify = args.includes("--verify");
const assetsDir = path.resolve(args.find((a) => !a.startsWith("--")) || "internal/gui/assets");

function findMatchingBrace(src, openIdx) {
  let depth = 0;
  let quote = "";
  let inLineComment = false;
  let inBlockComment = false;
  for (let i = openIdx; i < src.length; i++) {
    const ch = src[i];
    const next = src[i + 1];
    if (inLineComment) {
      if (ch === "\n") inLineComment = false;
      continue;
    }
    if (inBlockComment) {
      if (ch === "*" && next === "/") {
        inBlockComment = false;
        i++;
      }
      continue;
    }
    if (quote) {
      if (ch === "\\") {
        i++;
      } else if (ch === quote) {
        quote = "";
      }
      continue;
    }
    if (ch === "/" && next === "/") {
      inLineComment = true;
      i++;
      continue;
    }
    if (ch === "/" && next === "*") {
      inBlockComment = true;
      i++;
      continue;
    }
    if (ch === '"' || ch === "'" || ch === "`") {
      quote = ch;
      continue;
    }
    if (ch === "{") depth++;
    else if (ch === "}") {
      depth--;
      if (depth === 0) return i;
    }
  }
  throw new Error(`Unmatched '{' at offset ${openIdx}`);
}

function evalObjectLiteral(objSrc, filename) {
  return vm.runInNewContext(`(${objSrc})`, {}, { filename });
}

function splitCoreI18n(filePath) {
  const orig = fs.readFileSync(filePath, "utf8");
  const marker = "const I18N = {";
  const start = orig.indexOf(marker);
  if (start < 0) {
    if (orig.includes("globalThis.I18N")) {
      console.log(`core i18n already split: ${filePath}`);
      return { before: orig.length, afterLoader: orig.length, langs: 0 };
    }
    throw new Error(`Could not find "${marker}" in ${filePath}`);
  }
  const openBrace = start + marker.length - 1;
  const closeBrace = findMatchingBrace(orig, openBrace);
  const stmtEnd = orig[closeBrace + 1] === ";" ? closeBrace + 2 : closeBrace + 1;
  const objSrc = orig.slice(openBrace, closeBrace + 1);
  const origDict = evalObjectLiteral(objSrc, filePath);
  const langs = Object.keys(origDict);
  if (langs.length < 2) {
    throw new Error(`Expected multiple languages in ${filePath}, found: ${langs.join(", ")}`);
  }

  let tail = orig.slice(stmtEnd);
  const hasBootLocale = /\bconst\s+bootLocale\b/.test(tail);
  const helperBlock = `
const bootLocale = (() => {
  const p = new URLSearchParams(location.search).get("locale") || window.bootPrefs?.lang || "system";
  return p === "system" ? sysLocale((navigator.language || "").toLowerCase()) : p;
})();

const wordHashes = (() => {
  try { return JSON.parse(document.querySelector('script[type="importmap"]').textContent).imports || {}; } catch { return {}; }
})();
const wordSrc = (path) => (wordHashes["./" + path] || "./" + path).replace(/^\\.\\//, "");
`;

  if (!hasBootLocale) {
    const setLocAnchor = 'let locale = "en";\nfunction setLocale(pref) {';
    const altAnchor = 'let locale = "en";\r\nfunction setLocale(pref) {';
    const anchor = tail.includes(setLocAnchor) ? setLocAnchor : (tail.includes(altAnchor) ? altAnchor : null);
    if (!anchor) {
      throw new Error(`Could not find setLocale anchor in ${filePath}`);
    }
    const replacement = `${helperBlock}
let locale = "en";
function setLocale(pref) {
  const p = params.get("locale") || pref || "system";
  const sys = (navigator.language || "").toLowerCase();
  const next = p === "system" ? sysLocale(sys) : p;
  const changed = next !== locale;
  locale = next;
  const lang = LANG_TAGS[locale] || "en";
  if (document.documentElement.lang !== lang) document.documentElement.lang = lang;
  translateStatic();
  if (changed) loadPluginWords(locale);
}

function loadPluginWords(lang) {
  const loads = (window.pluginWordLoads || []).map((p) => p.load(lang)).filter(Boolean);
  if (!loads.length) return;
  Promise.all(loads).then(() => {
    translateStatic();
    window.magpie?.call?.(view, "relang");
  }, () => {});
}`;
    const fnRe = /let locale = "en";\r?\nfunction setLocale\(pref\)\s*\{/;
    const m = fnRe.exec(tail);
    if (!m) throw new Error(`setLocale regex failed in ${filePath}`);
    const fnOpen = tail.indexOf("{", m.index);
    const fnClose = findMatchingBrace(tail, fnOpen);
    tail = tail.slice(0, m.index) + replacement + tail.slice(fnClose + 1);
  }

  const filesObj = {};
  const loadsLines = [];
  for (const lang of langs) {
    const name = `i18n.${lang}.js`;
    filesObj[lang] = name;
    loadsLines.push(`    ${JSON.stringify(lang)}: () => import(new URL(srcOf(${JSON.stringify(name)}), document.baseURI).href),`);
  }

  const loaderSnippet = `var I18N = (globalThis.I18N ||= {});
(() => {
  const files = ${JSON.stringify(filesObj)};
  const loads = {
${loadsLines.join("\n")}
  };
  const loaded = new Set();
  const coreBoot = (() => {
    const p = new URLSearchParams(location.search).get("locale") || window.bootPrefs?.lang || "system";
    if (p !== "system") return p;
    const sys = (navigator.language || "").toLowerCase();
    if (/^zh-(tw|hk|mo|hant)\\b/.test(sys)) return "zh-TW";
    return /^(zh|ja|de|ko)/.test(sys) ? sys.slice(0, 2) : "en";
  })();
  const hashes = (() => {
    try { return JSON.parse(document.querySelector('script[type="importmap"]').textContent).imports || {}; } catch { return {}; }
  })();
  const srcOf = (p) => (hashes["./" + p] || "./" + p).replace(/^\\.\\//, "");
  if (coreBoot !== "en" && files[coreBoot]) {
    document.write('<script src="' + srcOf(files[coreBoot]) + '"><\\/script>');
    loaded.add(coreBoot);
  }
  (window.pluginWordLoads ||= []).unshift({
    id: "__core__",
    load(lang) {
      if (lang === "en" || loaded.has(lang) || !loads[lang]) return null;
      loaded.add(lang);
      return loads[lang]().catch(() => { loaded.delete(lang); });
    },
  });
})();`;

  const dir = path.dirname(filePath);
  const perLangSizes = {};
  for (const lang of langs) {
    const outFile = path.join(dir, `i18n.${lang}.js`);
    const content = `// Generated by split-i18n.mjs from i18n.js (${lang}).\n(globalThis.I18N ||= {})[${JSON.stringify(lang)}] = Object.assign(${JSON.stringify(origDict[lang])}, globalThis.I18N[${JSON.stringify(lang)}]);\n`;
    fs.writeFileSync(outFile, content, "utf8");
    perLangSizes[lang] = Buffer.byteLength(content, "utf8");
  }

  const newCore = orig.slice(0, start) + loaderSnippet + tail;
  fs.writeFileSync(filePath, newCore, "utf8");

  if (verify) {
    const loaderBuf = newCore;
    new vm.Script(loaderBuf, { filename: filePath });
    const ctx = vm.createContext({
      globalThis: null,
      window: {},
      location: { search: "?locale=en" },
      navigator: { language: "en-US" },
      URLSearchParams,
      URL,
      document: {
        baseURI: "http://127.0.0.1/",
        documentElement: { lang: "en" },
        querySelector: () => null,
        write() {},
        querySelectorAll: () => [],
      },
    });
    ctx.globalThis = ctx;
    ctx.window = ctx;
    vm.runInContext(loaderBuf, ctx, { filename: filePath });
    assert.deepEqual(Object.keys(ctx.I18N), [], "English boot must load zero translation dicts");
    for (const lang of langs) {
      const langFile = path.join(dir, `i18n.${lang}.js`);
      const langSrc = fs.readFileSync(langFile, "utf8");
      new vm.Script(langSrc, { filename: langFile });
      vm.runInContext(langSrc, ctx, { filename: langFile });
      assert.deepStrictEqual(
        Object.assign({}, ctx.I18N[lang]),
        Object.assign({}, origDict[lang]),
        `core i18n mismatch for ${lang}`,
      );
    }
  }

  return {
    before: Buffer.byteLength(orig, "utf8"),
    afterLoader: Buffer.byteLength(newCore, "utf8"),
    perLangSizes,
  };
}

function splitPluginI18n(filePath, relDir) {
  const orig = fs.readFileSync(filePath, "utf8");
  const marker = "magpie.strings({";
  const start = orig.indexOf(marker);
  if (start < 0) {
    console.log(`plugin i18n already split (skipped): ${relDir}/i18n.js`);
    return null;
  }
  const openBrace = start + marker.length - 1;
  const closeBrace = findMatchingBrace(orig, openBrace);
  const objSrc = orig.slice(openBrace, closeBrace + 1);
  const origDict = evalObjectLiteral(objSrc, filePath);
  const langs = Object.keys(origDict);
  if (langs.length < 2) {
    throw new Error(`Expected multiple languages in ${filePath}, found: ${langs.join(", ")}`);
  }

  const dir = path.dirname(filePath);
  const filesObj = {};
  const loadsLines = [];
  const perLangSizes = {};
  for (const lang of langs) {
    const fileName = `i18n.${lang}.js`;
    const webPath = `${relDir}/${fileName}`;
    filesObj[lang] = webPath;
    loadsLines.push(`    ${JSON.stringify(lang)}: () => import(new URL(wordSrc(${JSON.stringify(webPath)}), document.baseURI).href),`);
    const content = `// Generated by split-i18n.mjs from ${relDir}/i18n.js (${lang}).\nmagpie.strings(${JSON.stringify({ [lang]: origDict[lang] })});\n`;
    const outFile = path.join(dir, fileName);
    fs.writeFileSync(outFile, content, "utf8");
    perLangSizes[lang] = Buffer.byteLength(content, "utf8");
  }

  const id = path.basename(dir);
  const loader = `// Generated by split-i18n.mjs: loads only the active language for ${id}.
(() => {
  const files = ${JSON.stringify(filesObj)};
  const loads = {
${loadsLines.join("\n")}
  };
  const loaded = new Set();
  if (bootLocale !== "en" && files[bootLocale]) {
    document.write('<script src="' + wordSrc(files[bootLocale]) + '"><\\/script>');
    loaded.add(bootLocale);
  }
  (window.pluginWordLoads ||= []).push({
    id: ${JSON.stringify(id)},
    load(lang) {
      if (lang === "en" || loaded.has(lang) || !loads[lang]) return null;
      loaded.add(lang);
      return loads[lang]().catch(() => { loaded.delete(lang); });
    },
  });
})();
`;
  fs.writeFileSync(filePath, loader, "utf8");

  if (verify) {
    new vm.Script(loader, { filename: filePath });
    const captured = {};
    const ctx = vm.createContext({
      bootLocale: "en",
      wordSrc: (p) => p,
      window: {},
      document: { write() {}, baseURI: "http://127.0.0.1/" },
      URL,
      magpie: {
        strings(m) {
          for (const [k, v] of Object.entries(m)) {
            captured[k] = Object.assign(captured[k] || {}, v);
          }
        },
      },
    });
    vm.runInContext(loader, ctx, { filename: filePath });
    assert.deepEqual(Object.keys(captured), [], `${relDir}: English boot must load zero plugin dicts`);
    for (const lang of langs) {
      const langFile = path.join(dir, `i18n.${lang}.js`);
      const langSrc = fs.readFileSync(langFile, "utf8");
      new vm.Script(langSrc, { filename: langFile });
      vm.runInContext(langSrc, ctx, { filename: langFile });
      assert.deepStrictEqual(
        Object.assign({}, captured[lang]),
        Object.assign({}, origDict[lang]),
        `${relDir} i18n mismatch for ${lang}`,
      );
    }
  }

  return {
    relDir,
    before: Buffer.byteLength(orig, "utf8"),
    afterLoader: Buffer.byteLength(loader, "utf8"),
    perLangSizes,
  };
}

const coreFile = path.join(assetsDir, "i18n.js");
const coreRes = splitCoreI18n(coreFile);
let totalBefore = coreRes.before;
let totalAfterEn = coreRes.afterLoader;
let totalAfterZh = coreRes.afterLoader + (coreRes.perLangSizes?.zh || 0);
console.log(
  `core i18n.js: ${(coreRes.before / 1024).toFixed(1)} KiB -> loader ${(coreRes.afterLoader / 1024).toFixed(1)} KiB` +
    (coreRes.perLangSizes?.zh ? `, zh ${(coreRes.perLangSizes.zh / 1024).toFixed(1)} KiB` : ""),
);

const pluginsDir = path.join(assetsDir, "plugins");
if (fs.existsSync(pluginsDir)) {
  for (const ent of fs.readdirSync(pluginsDir, { withFileTypes: true })) {
    if (!ent.isDirectory()) continue;
    const f = path.join(pluginsDir, ent.name, "i18n.js");
    if (!fs.existsSync(f)) continue;
    const res = splitPluginI18n(f, `plugins/${ent.name}`);
    if (!res) continue;
    totalBefore += res.before;
    totalAfterEn += res.afterLoader;
    totalAfterZh += res.afterLoader + (res.perLangSizes.zh || 0);
    console.log(
      `${res.relDir}/i18n.js: ${(res.before / 1024).toFixed(1)} KiB -> loader ${(res.afterLoader / 1024).toFixed(1)} KiB, zh ${(res.perLangSizes.zh / 1024).toFixed(1)} KiB`,
    );
  }
}

console.log(
  `TOTAL i18n parsed on window open: ${(totalBefore / 1024 / 1024).toFixed(2)} MiB -> ` +
    `en ${(totalAfterEn / 1024).toFixed(1)} KiB (-${((1 - totalAfterEn / totalBefore) * 100).toFixed(1)}%), ` +
    `zh ${(totalAfterZh / 1024 / 1024).toFixed(2)} MiB (-${((1 - totalAfterZh / totalBefore) * 100).toFixed(1)}%)` +
    (verify ? " [verified round-trip exact]" : ""),
);
