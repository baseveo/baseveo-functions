import { z } from "npm:zod@4.1.12";
import { encodeHex } from "jsr:@std/encoding@1.0.10/hex";
import { greeting } from "../_shared/greeting.ts";

export default () => Response.json({ hex: encodeHex("a"), text: z.string().parse(greeting) });
