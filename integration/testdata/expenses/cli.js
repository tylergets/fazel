

const purchases = JSON.parse(readFileSync(process.argv[2], "utf8"));
const { categories, total } = summarize(purchases);
const dollars = cents => `$${(cents / 100).toFixed(2)}`;
for (const category of [...categories.keys()].sort()) {
  console.log(`${category}: ${dollars(categories.get(category))}`);
}
console.log(`Total: ${dollars(total)}`);
