// css-select 4/5 and cheerio-select 2 still use domutils as their DOM
// adapter. domutils 4 moved the isTag export to domhandler.
export * from "domutils-upstream";
export { isTag } from "domhandler";
