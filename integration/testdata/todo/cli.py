

parser = argparse.ArgumentParser(description="Manage a todo list")
parser.add_argument("database", type=Path)
commands = parser.add_subparsers(dest="command", required=True)
commands.add_parser("add").add_argument("title")
commands.add_parser("done").add_argument("number", type=int)
commands.add_parser("list")
args = parser.parse_args()
tasks = load(args.database)
if args.command == "list":
    for number, task in enumerate(tasks, 1):
        mark = "x" if task["done"] else " "
        print(f"{number}. [{mark}] {task['title']}")
else:
    if args.command == "add":
        tasks.append({"title": args.title, "done": False})
    else:
        if not 1 <= args.number <= len(tasks):
            parser.error("unknown task number")
        tasks[args.number - 1]["done"] = True
    save(args.database, tasks)
