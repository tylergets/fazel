#!/usr/bin/env node
const { readFileSync } = require("node:fs");

function summarize(purchases) {
  const categories = new Map();
  let total = 0;
  for (const { category, cents } of purchases) {
    if (!category || !Number.isSafeInteger(cents)) {
      throw new Error("Each purchase needs a category and an integer amount in cents");
    }
    categories.set(category, (categories.get(category) ?? 0) + cents);
    total += cents;
  }
  return { categories, total };
}
