// The entry point of a function whose context is reused: "context": "process".
import { answers, listen, load } from "./platform.js";

listen(answers(await load()));
