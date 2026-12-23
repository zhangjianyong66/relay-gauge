window.artworkExamples = ["\u003c!doctype html>\n\u003chtml lang=\"zh-CN\">\n\u003chead>\n  \u003cmeta charset=\"utf-8\">\n  \u003cmeta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n  \u003ctitle>Pelican on a Bicycle\u003c/title>\n  \u003cstyle>\n    :root {\n      color-scheme: light;\n      --sky: #a9dce0;\n      --sun: #f7d47a;\n      --ink: #263a3a;\n      --ground: #e8dfc9;\n    }\n    * { box-sizing: border-box; }\n    html, body { width: 100%; height: 100%; margin: 0; }\n    body {\n      display: grid;\n      place-items: center;\n      overflow: hidden;\n      background: #dce7dc;\n      font-family: system-ui, sans-serif;\n    }\n    svg {\n      display: block;\n      width: min(100vw, 150vh);\n      height: auto;\n      max-height: 100vh;\n    }\n    .cloud { animation: drift 18s linear infinite; }\n    .cloud.late { animation-delay: -9s; }\n    .wheel { transform-box: view-box; transform-origin: 0px 0px; }\n    .wheel.left { transform-origin: 264px 396px; animation: spin 2.2s linear infinite; }\n    .wheel.right { transform-origin: 536px 396px; animation: spin 2.2s linear infinite; }\n    .pedals { transform-box: view-box; transform-origin: 400px 360px; animation: spin 1.1s linear infinite; }\n    .rider { animation: ride 1.1s ease-in-out infinite; }\n    .body-bob { animation: bob 1.1s ease-in-out infinite; }\n    .wing { transform-box: fill-box; transform-origin: 8% 20%; animation: flap 1.1s ease-in-out infinite; }\n    .leg-a { transform-box: view-box; transform-origin: 370px 304px; animation: pedal-a 1.1s ease-in-out infinite; }\n    .leg-b { transform-box: view-box; transform-origin: 370px 304px; animation: pedal-b 1.1s ease-in-out infinite; }\n    .beak { animation: beak-sway 2.2s ease-in-out infinite; transform-box: fill-box; transform-origin: 0 50%; }\n    @keyframes spin { to { transform: rotate(360deg); } }\n    @keyframes drift { from { transform: translateX(-180px); } to { transform: translateX(900px); } }\n    @keyframes bob { 0%, 100% { transform: translateY(0); } 50% { transform: translateY(-4px); } }\n    @keyframes ride { 0%, 100% { transform: translateX(0); } 50% { transform: translateX(2px); } }\n    @keyframes flap { 0%, 100% { transform: rotate(0deg); } 50% { transform: rotate(-9deg); } }\n    @keyframes pedal-a { 0%, 100% { transform: rotate(-14deg); } 50% { transform: rotate(18deg); } }\n    @keyframes pedal-b { 0%, 100% { transform: rotate(18deg); } 50% { transform: rotate(-14deg); } }\n    @keyframes beak-sway { 0%, 100% { transform: rotate(0deg); } 50% { transform: rotate(1.5deg); } }\n    @media (prefers-reduced-motion: reduce) {\n      *, *::before, *::after { animation-duration: 12s !important; }\n    }\n  \u003c/style>\n\u003c/head>\n\u003cbody>\n\u003csvg viewBox=\"0 0 800 520\" role=\"img\" aria-labelledby=\"title desc\" xmlns=\"http://www.w3.org/2000/svg\">\n  \u003ctitle id=\"title\">A pelican riding a bicycle\u003c/title>\n  \u003cdesc id=\"desc\">A cheerful pelican pedals along a sunny coastal path.\u003c/desc>\n  \u003cdefs>\n    \u003clinearGradient id=\"sky\" x2=\"0\" y2=\"1\">\n      \u003cstop stop-color=\"#a9dce0\"/>\u003cstop offset=\"1\" stop-color=\"#e5efdc\"/>\n    \u003c/linearGradient>\n    \u003clinearGradient id=\"beak\" x2=\"0\" y2=\"1\">\n      \u003cstop stop-color=\"#ffd76e\"/>\u003cstop offset=\"1\" stop-color=\"#ef9d43\"/>\n    \u003c/linearGradient>\n    \u003clinearGradient id=\"feather\" x2=\"0\" y2=\"1\">\n      \u003cstop stop-color=\"#fffdf2\"/>\u003cstop offset=\"1\" stop-color=\"#e9e8d7\"/>\n    \u003c/linearGradient>\n    \u003cfilter id=\"softShadow\" x=\"-30%\" y=\"-30%\" width=\"160%\" height=\"180%\">\n      \u003cfeGaussianBlur stdDeviation=\"5\"/>\n    \u003c/filter>\n  \u003c/defs>\n\n  \u003crect width=\"800\" height=\"520\" fill=\"url(#sky)\"/>\n  \u003ccircle cx=\"655\" cy=\"95\" r=\"43\" fill=\"#f7d47a\"/>\n  \u003ccircle cx=\"655\" cy=\"95\" r=\"55\" fill=\"#f7d47a\" opacity=\".16\"/>\n  \u003cg fill=\"#fffdf4\" opacity=\".83\">\n    \u003cg class=\"cloud\" transform=\"translate(120 105)\">\u003cellipse cx=\"0\" cy=\"12\" rx=\"44\" ry=\"12\"/>\u003ccircle cx=\"-18\" cy=\"5\" r=\"17\"/>\u003ccircle cx=\"3\" cy=\"-2\" r=\"23\"/>\u003ccircle cx=\"27\" cy=\"8\" r=\"15\"/>\u003c/g>\n    \u003cg class=\"cloud late\" transform=\"translate(545 158) scale(.72)\">\u003cellipse cx=\"0\" cy=\"12\" rx=\"44\" ry=\"12\"/>\u003ccircle cx=\"-18\" cy=\"5\" r=\"17\"/>\u003ccircle cx=\"3\" cy=\"-2\" r=\"23\"/>\u003ccircle cx=\"27\" cy=\"8\" r=\"15\"/>\u003c/g>\n  \u003c/g>\n  \u003cpath d=\"M0 300 Q145 250 270 297 T530 286 T800 295 V520 H0Z\" fill=\"#88b9a2\"/>\n  \u003cpath d=\"M0 345 Q155 307 307 340 T610 331 T800 338 V520 H0Z\" fill=\"#75a994\"/>\n  \u003cpath d=\"M0 388 Q190 360 365 387 T800 374 V520 H0Z\" fill=\"#75c5c3\" opacity=\".7\"/>\n  \u003cpath d=\"M0 419 Q170 394 330 419 T800 407 V520 H0Z\" fill=\"#e8dfc9\"/>\n  \u003cpath d=\"M0 459 Q207 442 405 462 T800 447 V520 H0Z\" fill=\"#d5c8aa\" opacity=\".5\"/>\n  \u003cg fill=\"#f6efdc\" opacity=\".78\">\n    \u003cpath d=\"M78 420h54l-11 3H90z\"/>\u003cpath d=\"M629 414h74l-13 3h-49z\"/>\u003cpath d=\"M208 445h40l-7 2h-29z\"/>\n  \u003c/g>\n\n  \u003cellipse cx=\"400\" cy=\"424\" rx=\"184\" ry=\"17\" fill=\"#455d54\" opacity=\".18\" filter=\"url(#softShadow)\"/>\n\n  \u003c!-- Bicycle frame -->\n  \u003cg fill=\"none\" stroke-linecap=\"round\" stroke-linejoin=\"round\">\n    \u003cg stroke=\"#293f3c\" stroke-width=\"5\">\n      \u003ccircle cx=\"264\" cy=\"396\" r=\"62\"/>\n      \u003ccircle cx=\"536\" cy=\"396\" r=\"62\"/>\n      \u003cpath d=\"M264 396 354 333 400 396 264 396M400 396 470 328 536 396M354 333 470 328M463 320h30M354 333l-14-20\"/>\n      \u003cpath d=\"M386 396h28M400 396l-26 27M400 396l27-27\" stroke-width=\"4\"/>\n    \u003c/g>\n    \u003cg stroke=\"#f5f1df\" stroke-width=\"2\" opacity=\".75\">\n      \u003ccircle cx=\"264\" cy=\"396\" r=\"55\"/>\u003ccircle cx=\"536\" cy=\"396\" r=\"55\"/>\n      \u003cpath d=\"M264 341v110M209 396h110M225 357l78 78M303 357l-78 78\"/>\n      \u003cpath d=\"M536 341v110M481 396h110M497 357l78 78M575 357l-78 78\"/>\n    \u003c/g>\n    \u003cpath d=\"M338 312h31M458 319h39\" stroke=\"#293f3c\" stroke-width=\"7\"/>\n  \u003c/g>\n  \u003cg class=\"wheel left\" fill=\"none\" stroke=\"#f5f1df\" stroke-width=\"2\" opacity=\".75\">\n    \u003cpath d=\"M264 341v110M209 396h110M225 357l78 78M303 357l-78 78\"/>\n  \u003c/g>\n  \u003cg class=\"wheel right\" fill=\"none\" stroke=\"#f5f1df\" stroke-width=\"2\" opacity=\".75\">\n    \u003cpath d=\"M536 341v110M481 396h110M497 357l78 78M575 357l-78 78\"/>\n  \u003c/g>\n  \u003cg class=\"pedals\" stroke=\"#293f3c\" stroke-width=\"4\" stroke-linecap=\"round\">\n    \u003cpath d=\"M400 396 427 369M422 369h15M400 396l-26 27M367 423h15\"/>\n  \u003c/g>\n\n  \u003c!-- Pelican rider -->\n  \u003cg class=\"rider\">\n    \u003cg class=\"body-bob\">\n      \u003c!-- tail -->\n      \u003cpath d=\"M375 263 Q345 255 328 275 Q350 273 370 286Z\" fill=\"#e9e8d7\" stroke=\"#647c72\" stroke-width=\"2\"/>\n      \u003c!-- body -->\n      \u003cpath d=\"M365 207 Q405 185 440 212 Q461 232 444 270 Q430 300 389 300 Q355 297 343 273 Q334 252 348 228Z\" fill=\"url(#feather)\" stroke=\"#647c72\" stroke-width=\"2.5\"/>\n      \u003cpath class=\"wing\" d=\"M371 227 Q400 210 428 232 Q419 253 389 271 Q372 263 361 246Z\" fill=\"#d9dfd1\" stroke=\"#839286\" stroke-width=\"2\"/>\n      \u003cpath d=\"M380 239 Q397 231 414 238M375 248 Q394 244 407 249\" fill=\"none\" stroke=\"#a8b2a3\" stroke-width=\"2\" stroke-linecap=\"round\"/>\n      \u003c!-- neck -->\n      \u003cpath d=\"M419 228 Q447 200 430 164 Q421 145 439 130 Q455 119 467 135 Q455 139 452 150 Q447 166 461 187 Q475 209 455 238Z\" fill=\"url(#feather)\" stroke=\"#647c72\" stroke-width=\"2.5\"/>\n      \u003c!-- head -->\n      \u003cpath d=\"M429 139 Q427 111 452 99 Q480 86 501 105 Q515 118 502 140 Q488 158 456 153Z\" fill=\"url(#feather)\" stroke=\"#647c72\" stroke-width=\"2.5\"/>\n      \u003cpath d=\"M447 106 Q459 94 471 98\" fill=\"none\" stroke=\"#d2d2c4\" stroke-width=\"3\" stroke-linecap=\"round\"/>\n      \u003c!-- eye -->\n      \u003ccircle cx=\"486\" cy=\"117\" r=\"7\" fill=\"#fff\"/>\n      \u003ccircle cx=\"488\" cy=\"118\" r=\"3.8\" fill=\"#263a3a\"/>\n      \u003ccircle cx=\"489\" cy=\"116.5\" r=\"1.2\" fill=\"#fff\"/>\n      \u003c!-- beak and pouch -->\n      \u003cg class=\"beak\">\n        \u003cpath d=\"M498 126 Q530 122 579 139 Q550 151 507 147Z\" fill=\"url(#beak)\" stroke=\"#b87535\" stroke-width=\"2.5\" stroke-linejoin=\"round\"/>\n        \u003cpath d=\"M507 146 Q535 155 577 140 Q568 176 535 185 Q516 181 507 146Z\" fill=\"#ef9d72\" stroke=\"#c77755\" stroke-width=\"2.5\"/>\n        \u003cpath d=\"M518 153 Q541 160 565 148\" fill=\"none\" stroke=\"#f8c09a\" stroke-width=\"3\" stroke-linecap=\"round\"/>\n        \u003cpath d=\"M512 137 Q540 136 562 141\" fill=\"none\" stroke=\"#a66b35\" stroke-width=\"1.8\"/>\n      \u003c/g>\n      \u003c!-- legs -->\n      \u003cg fill=\"none\" stroke=\"#d78043\" stroke-width=\"7\" stroke-linecap=\"round\" stroke-linejoin=\"round\">\n        \u003cg class=\"leg-a\">\u003cpath d=\"M374 286 386 325 402 368\"/>\u003cpath d=\"M402 368l15 2-1 7h-17\" stroke-width=\"5\"/>\u003c/g>\n        \u003cg class=\"leg-b\">\u003cpath d=\"M410 285 393 323 374 395\"/>\u003cpath d=\"M374 395l-14 1-1 7h18\" stroke-width=\"5\"/>\u003c/g>\n      \u003c/g>\n      \u003c!-- scarf -->\n      \u003cpath d=\"M430 178 Q447 185 460 176 L466 188 Q449 200 434 191Z\" fill=\"#d66f50\"/>\n      \u003cpath d=\"M448 190 Q455 204 447 216 Q462 210 464 192Z\" fill=\"#d66f50\"/>\n    \u003c/g>\n    \u003c!-- hands on handlebars -->\n    \u003cpath d=\"M453 206 Q475 239 489 316\" fill=\"none\" stroke=\"#e9e8d7\" stroke-width=\"9\" stroke-linecap=\"round\"/>\n    \u003ccircle cx=\"489\" cy=\"316\" r=\"5\" fill=\"#d78043\"/>\n  \u003c/g>\n\n  \u003c!-- little coastal plants -->\n  \u003cg fill=\"none\" stroke=\"#527d63\" stroke-width=\"3\" stroke-linecap=\"round\">\n    \u003cpath d=\"M93 421v-26m0 12q-13-10-13-18m13 13q12-13 12-20M708 414v-27m0 17q-13-10-15-18m15 12q11-12 13-19\"/>\n  \u003c/g>\n  \u003cg fill=\"#6b9a70\">\n    \u003cellipse cx=\"80\" cy=\"394\" rx=\"8\" ry=\"4\" transform=\"rotate(35 80 394)\"/>\u003cellipse cx=\"105\" cy=\"389\" rx=\"8\" ry=\"4\" transform=\"rotate(-35 105 389)\"/>\n    \u003cellipse cx=\"693\" cy=\"389\" rx=\"8\" ry=\"4\" transform=\"rotate(35 693 389)\"/>\u003cellipse cx=\"721\" cy=\"385\" rx=\"8\" ry=\"4\" transform=\"rotate(-35 721 385)\"/>\n  \u003c/g>\n\u003c/svg>\n\u003c/body>\n\u003c/html>\n", "\u003c!doctype html>\n\u003chtml lang=\"en\">\n\u003chead>\n  \u003cmeta charset=\"utf-8\">\n  \u003cmeta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n  \u003ctitle>Pelican on a Bicycle\u003c/title>\n  \u003cstyle>\n    * { box-sizing: border-box; }\n    html, body { width: 100%; height: 100%; margin: 0; overflow: hidden; }\n    body {\n      display: grid;\n      place-items: center;\n      background: #d8eff0;\n      font-family: system-ui, sans-serif;\n    }\n    svg { display: block; width: min(100vw, 150vh); height: auto; max-height: 100vh; }\n    .wheel { transform-box: view-box; transform-origin: center; animation: spin 1.65s linear infinite; }\n    .bike-frame { stroke: #da5c3f; stroke-width: 8; stroke-linecap: round; stroke-linejoin: round; fill: none; }\n    .spoke { stroke: #557d80; stroke-width: 2.2; }\n    .tire { fill: none; stroke: #29494b; stroke-width: 9; }\n    .rim { fill: none; stroke: #f5fbf7; stroke-width: 3; }\n    .bird { transform-box: fill-box; transform-origin: center bottom; animation: ride 1.65s ease-in-out infinite; }\n    .pedals { transform-box: view-box; transform-origin: 510px 440px; animation: spin 1.65s linear infinite; }\n    .ground { animation: ground 1.65s linear infinite; }\n    .beak { transform-box: fill-box; transform-origin: 12% 50%; animation: beak 2.4s ease-in-out infinite; }\n    @keyframes spin { to { transform: rotate(360deg); } }\n    @keyframes ride { 0%, 100% { transform: translateY(0) rotate(-1deg); } 50% { transform: translateY(-5px) rotate(1deg); } }\n    @keyframes ground { to { transform: translateX(-120px); } }\n    @keyframes beak { 0%, 78%, 100% { transform: rotate(0); } 84%, 91% { transform: rotate(-6deg); } }\n    @media (prefers-reduced-motion: reduce) { *, *::before, *::after { animation-duration: 6s !important; } }\n  \u003c/style>\n\u003c/head>\n\u003cbody>\n  \u003csvg viewBox=\"0 0 900 600\" role=\"img\" aria-label=\"A white pelican rides a red bicycle along a seaside path\">\n    \u003cdefs>\n      \u003clinearGradient id=\"water\" x2=\"0\" y2=\"1\">\n        \u003cstop stop-color=\"#a8d9d9\"/>\n        \u003cstop offset=\"1\" stop-color=\"#76b8bb\"/>\n      \u003c/linearGradient>\n      \u003clinearGradient id=\"feather\" x2=\"0.8\" y2=\"1\">\n        \u003cstop stop-color=\"#fffef5\"/>\n        \u003cstop offset=\"1\" stop-color=\"#d8e5df\"/>\n      \u003c/linearGradient>\n      \u003cfilter id=\"softShadow\" x=\"-50%\" y=\"-50%\" width=\"200%\" height=\"200%\">\n        \u003cfeGaussianBlur stdDeviation=\"5\"/>\n      \u003c/filter>\n    \u003c/defs>\n    \u003crect width=\"900\" height=\"600\" fill=\"#d8eff0\"/>\n    \u003ccircle cx=\"744\" cy=\"112\" r=\"47\" fill=\"#f3c66e\"/>\n    \u003cpath d=\"M0 286 Q115 260 222 285 T450 281 T680 284 T900 270 V430 H0Z\" fill=\"url(#water)\"/>\n    \u003cpath d=\"M0 320 Q90 306 180 320 T360 320 T540 318 T720 320 T900 310\" fill=\"none\" stroke=\"#d4eeee\" stroke-width=\"5\" opacity=\".8\"/>\n    \u003cpath d=\"M0 355 Q100 342 200 356 T400 354 T600 355 T800 348 T1000 352\" fill=\"none\" stroke=\"#c7e6e5\" stroke-width=\"3\" opacity=\".8\"/>\n    \u003cpath d=\"M0 415 Q200 385 405 411 T900 405 V600 H0Z\" fill=\"#e8d8b3\"/>\n    \u003cpath d=\"M0 472 Q210 450 420 470 T900 465\" fill=\"none\" stroke=\"#d6c39a\" stroke-width=\"3\"/>\n    \u003cg opacity=\".6\" fill=\"#fff8e7\">\n      \u003cpath d=\"M112 110h66M145 94v32M818 220h46M841 206v28\" stroke=\"#fff8e7\" stroke-width=\"4\"/>\n      \u003ccircle cx=\"306\" cy=\"145\" r=\"3\"/>\u003ccircle cx=\"333\" cy=\"125\" r=\"2\"/>\u003ccircle cx=\"369\" cy=\"152\" r=\"3\"/>\n    \u003c/g>\n    \u003cellipse cx=\"493\" cy=\"492\" rx=\"252\" ry=\"16\" fill=\"#5a7773\" opacity=\".22\" filter=\"url(#softShadow)\"/>\n\n    \u003c!-- Bicycle wheels and frame -->\n    \u003cg class=\"wheel\" aria-hidden=\"true\">\n      \u003ccircle class=\"tire\" cx=\"330\" cy=\"440\" r=\"77\"/>\n      \u003ccircle class=\"rim\" cx=\"330\" cy=\"440\" r=\"68\"/>\n      \u003cg class=\"spoke\">\n        \u003cpath d=\"M330 372V508M262 440H398M282 392L378 488M378 392L282 488M304 375L356 505M265 414L395 466M265 466L395 414M304 505L356 375\"/>\n      \u003c/g>\n      \u003ccircle cx=\"330\" cy=\"440\" r=\"8\" fill=\"#da5c3f\"/>\n    \u003c/g>\n    \u003cg class=\"wheel\" aria-hidden=\"true\">\n      \u003ccircle class=\"tire\" cx=\"640\" cy=\"440\" r=\"77\"/>\n      \u003ccircle class=\"rim\" cx=\"640\" cy=\"440\" r=\"68\"/>\n      \u003cg class=\"spoke\">\n        \u003cpath d=\"M640 372V508M572 440H708M592 392L688 488M688 392L592 488M614 375L666 505M575 414L705 466M575 466L705 414M614 505L666 375\"/>\n      \u003c/g>\n      \u003ccircle cx=\"640\" cy=\"440\" r=\"8\" fill=\"#da5c3f\"/>\n    \u003c/g>\n    \u003cpath class=\"bike-frame\" d=\"M330 440 L425 440 L464 352 L518 440 L330 440 M425 440 L518 440 L640 440 M464 352 L475 337 M452 337 L490 337 M630 440 L619 338 M605 338 L638 338\"/>\n    \u003cpath d=\"M407 438 L428 438 M516 440 L529 440\" stroke=\"#29494b\" stroke-width=\"8\" stroke-linecap=\"round\"/>\n    \u003cg class=\"pedals\" fill=\"none\" stroke=\"#29494b\" stroke-width=\"5\" stroke-linecap=\"round\">\n      \u003cpath d=\"M510 440 L532 462 M500 418 L510 440 L488 462 M481 462 H495 M525 462 H539\"/>\n    \u003c/g>\n\n    \u003c!-- The rider -->\n    \u003cg class=\"bird\">\n      \u003c!-- tail feathers -->\n      \u003cpath d=\"M482 282 Q462 257 439 253 Q448 279 475 296Z\" fill=\"#c9d9d5\" stroke=\"#94aaa5\" stroke-width=\"2\"/>\n      \u003cpath d=\"M477 289 Q451 277 432 281 Q450 300 477 303Z\" fill=\"#edf1e6\" stroke=\"#aebdb5\" stroke-width=\"2\"/>\n      \u003c!-- body -->\n      \u003cpath d=\"M462 230 C487 198 542 198 568 223 C590 245 581 282 553 300 C529 316 488 306 468 285 C450 267 447 248 462 230Z\" fill=\"url(#feather)\" stroke=\"#a9bbb5\" stroke-width=\"3\"/>\n      \u003cpath d=\"M480 246 Q516 221 558 242 Q547 276 507 283 Q484 274 480 246Z\" fill=\"#f8f8ed\" opacity=\".85\"/>\n      \u003c!-- folded wing -->\n      \u003cpath d=\"M480 250 Q514 226 548 245 Q528 277 493 278 Q479 268 480 250Z\" fill=\"#d5e1d9\" stroke=\"#acbdb5\" stroke-width=\"2\"/>\n      \u003cpath d=\"M491 255 Q516 242 538 248 M495 264 Q516 255 531 254\" fill=\"none\" stroke=\"#b2c3ba\" stroke-width=\"2\"/>\n      \u003c!-- long neck -->\n      \u003cpath d=\"M548 238 C561 211 570 174 557 145 C549 127 526 120 510 131 C496 141 499 161 512 170 C530 182 534 203 523 226Z\" fill=\"url(#feather)\" stroke=\"#a9bbb5\" stroke-width=\"3\"/>\n      \u003cpath d=\"M518 168 Q535 170 547 160\" fill=\"none\" stroke=\"#c2d0c9\" stroke-width=\"3\"/>\n      \u003c!-- head -->\n      \u003cpath d=\"M505 137 C502 116 518 101 539 102 C561 103 575 119 571 137 C568 154 552 165 531 160 C517 157 507 149 505 137Z\" fill=\"#fffdf3\" stroke=\"#a9bbb5\" stroke-width=\"3\"/>\n      \u003ccircle cx=\"552\" cy=\"123\" r=\"5.5\" fill=\"#263d3d\"/>\n      \u003ccircle cx=\"554\" cy=\"121\" r=\"1.6\" fill=\"white\"/>\n      \u003cpath d=\"M568 134 Q594 133 613 142 Q599 151 570 148Z\" fill=\"#e5a23c\" stroke=\"#a86b2f\" stroke-width=\"2\"/>\n      \u003cpath class=\"beak\" d=\"M610 141 Q634 145 647 157 Q630 165 612 158Z\" fill=\"#f0b34e\" stroke=\"#b87634\" stroke-width=\"2\"/>\n      \u003cpath d=\"M612 147 Q630 149 641 157 Q633 177 621 183 Q608 173 612 147Z\" fill=\"#f2bd68\" stroke=\"#b87634\" stroke-width=\"2\"/>\n      \u003cpath d=\"M614 154 Q626 157 637 158\" fill=\"none\" stroke=\"#ce8b3f\" stroke-width=\"2\"/>\n      \u003c!-- feet on pedals -->\n      \u003cpath d=\"M497 302 Q500 331 493 354 L483 386 Q480 396 489 398 L506 398 Q514 395 510 386 L505 355 L520 312Z\" fill=\"#e6a343\" stroke=\"#aa6f36\" stroke-width=\"2.5\"/>\n      \u003cpath d=\"M545 299 Q554 322 550 345 L540 374 Q536 385 546 389 L562 389 Q570 386 566 377 L561 345 L570 309Z\" fill=\"#e6a343\" stroke=\"#aa6f36\" stroke-width=\"2.5\"/>\n      \u003cpath d=\"M486 396 Q498 391 509 398 L518 404 L488 407 Q480 405 486 396Z\" fill=\"#db8f37\"/>\n      \u003cpath d=\"M542 386 Q552 381 564 389 L574 395 L545 398 Q537 396 542 386Z\" fill=\"#db8f37\"/>\n      \u003c!-- wing reaching handlebar -->\n      \u003cpath d=\"M565 249 Q592 247 612 270 L626 320 Q629 330 620 334 Q612 337 608 327 L590 293 Q577 283 558 282Z\" fill=\"url(#feather)\" stroke=\"#a9bbb5\" stroke-width=\"3\"/>\n      \u003cpath d=\"M614 326 Q624 320 632 326 Q638 332 630 337 L620 339\" fill=\"none\" stroke=\"#e6a343\" stroke-width=\"6\" stroke-linecap=\"round\"/>\n    \u003c/g>\n    \u003cg class=\"ground\" opacity=\".8\" stroke=\"#9eaf91\" stroke-linecap=\"round\">\n      \u003cpath d=\"M90 515h66M180 529h42M715 513h74M817 530h34\" stroke-width=\"3\"/>\n      \u003cpath d=\"M115 512l-8-8M130 512l8-9M744 510l-7-8M765 510l8-8\" stroke-width=\"2\"/>\n    \u003c/g>\n  \u003c/svg>\n\u003c/body>\n\u003c/html>\n"];


function detectionReviews() {
 const reviews = new Map();
 for (const work of window.detectionHistory()) {
  if (work.status !== 'complete') continue;
  const key = JSON.stringify([work.station, work.group, work.model]);
  if (!reviews.has(key)) reviews.set(key, {station:work.station, group:work.group, model:work.model, pending:!work.verdict});
  const review = reviews.get(key);
  if (!review.verdict && work.verdict) review.verdict = work.verdict;
 }
 return reviews;
}

function reviewLabel(review) {
 if (!review) return '待判断';
 if (!review.pending) return review.verdict;
 return review.verdict ? '上次' + review.verdict + ' · 新作品待判断' : '新作品待判断';
}

function activeDetection(history, target) {
 return history.find(task => task.station === target.station && task.group === target.group &&
  (task.status === 'queued' || task.status === 'running'));
}

function detectionProgress(task) {
 return task.status === 'queued' ? '排队中' : '生成中';
}

(() => {
 const sessions = new WeakMap();
 const fixedPrompt = [
  '每次独立完成同一道题：创建一个可直接在浏览器中打开的 HTML，用内联 SVG 绘制一只鹈鹕骑自行车的 2D 动画。打开即播放。构图、造型与运动实现由本次生成决定。',
  '仅使用当前提示中的信息，从零编写完整 HTML。不要读取任何文件、查找示例、联网或调用其他技能。将所需样式与动画逻辑包含在文件内，不引用外部资源。'
 ];
 const styles = `
  .detection-toolbar { display:grid; gap:12px; }
  .detection-toolbar .prompt { color:var(--muted); font-size:12px; }
  .detection-toolbar details { border-top:1px solid var(--line); padding-top:10px; }
  .detection-toolbar summary { cursor:pointer; font-weight:650; display:flex; gap:8px; align-items:center; }
  .detection-tasks { display:grid; gap:6px; margin-top:10px; }
  .detection-task { display:flex; align-items:center; justify-content:space-between; gap:10px; padding:8px 0; border-top:1px solid var(--line); }
  .detection-expanded-cell { padding:0!important; white-space:normal; background:#f8faf6; }
  .detection-inline { padding:16px 18px; display:grid; gap:12px; }
  .detection-inline header { display:flex; align-items:center; justify-content:space-between; gap:12px; }
  .detection-inline form { display:flex; flex-wrap:wrap; align-items:end; gap:10px; }
  .detection-inline .field { min-width:min(280px,100%); margin:0; }
  .detection-inline .field input { width:100%; }
  .detection-inline .group-default { white-space:nowrap; }
  .detection-return { margin-left:auto; }
  .detection-route-choice { background:#edf5e7; }
  @media(max-width:640px) {
   .detection-inline { padding:14px 10px; }
   .detection-inline form { align-items:stretch; }
   .detection-inline .field { width:100%; }
   .detection-inline form .btn { width:100%; }
   .detection-task { align-items:flex-start; }
  }
 `;

 function groupKey(station, group) {
  return JSON.stringify([station, group]);
 }

 function session() {
  const data = window.demo;
  if (sessions.has(data)) return sessions.get(data);
  const route = data.routes.find(({ station, group }) =>
   data.stations.some(item => item.name === station && item.groups.includes(group))
  );
  const station = data.stations.find(item => item.name === route?.station) ||
   data.stations.find(item => item.groups.length) || data.stations[0];
  const originalTarget = {station:'北辰 AI',group:'标准组',model:'gpt-5.4'};
  const history = data.scenario !== 'empty' ? [
   { ...originalTarget, id:2, artwork:1, time:'2026/12/10 15:32:00', status:'complete' },
   { ...originalTarget, id:1, artwork:0, time:'2026/12/09 10:18:00', status:'complete' }
  ] : [];
  if (['failure','future'].includes(data.scenario)) {
   history.unshift({ ...originalTarget, id:3, time:'2026/12/10 15:36:00', status:'failed', error:'超时' });
  }
  let nextId = 4;
  if (data.scenario === 'future') {
   history.find(record => record.id === 1).verdict = '过关';
   for (const [group, model, verdict] of [
    ['低倍率组','gpt-5.4','过关'],
    ['通用组','gpt-5.4','不过关'],
    ['通用组','gpt-5.3-codex','过关']
   ]) {
    history.unshift({station:'云帆 API', group, model, verdict, id:nextId, artwork:nextId%2, time:'2026/12/11 09:00:00', status:'complete'});
    nextId++;
   }
   if (Array.isArray(data.requests)) {
    for (const [targetStation, targetGroup, model] of [
     ['北辰 AI','标准组','gpt-5.1'],
     ['云帆 API','通用组','gpt-5.1'],
     ['北辰 AI','优先组','gpt-5.4']
    ]) {
     history.push({station:targetStation, group:targetGroup, model, verdict:'过关', id:nextId, artwork:nextId%2, time:'2026/12/08 10:00:00', status:'complete'});
     nextId++;
    }
   }
  }
  const state = {
   history,
   nextId,
   globalDefaultModel:'gpt-5.4',
   groupDefaults:{},
   groupSelections:{},
   expandedKey:'',
   routeChoiceModel:'',
   previousDirectoryModel:'',
   returnLabel:'',
   onReturn:null
  };
  if (route) state.groupSelections[groupKey(route.station,route.group)] = route.model;
  sessions.set(data, state);
  return state;
 }

 function options(values, current) {
  return values.map(value => `<option value="${escapeHTML(value)}"${value === current ? ' selected' : ''}>${escapeHTML(value)}</option>`).join('');
 }

 window.detectionHistory = () => session().history;

 function supportedModels(station, group) {
  const state = session();
  const names = new Set([
   ...window.demo.routes.filter(route => route.station === station && route.group === group).map(route => route.model),
   ...state.history.filter(work => work.station === station && work.group === group).map(work => work.model),
   ...models,
   'gpt-5.1',
   'gpt-5-mini'
  ]);
  return [...names].filter(model => /^gpt-/i.test(model) && !(model === 'gpt-5-mini' && group === '低倍率组')).sort();
 }

 window.detectionSupports = (station, group, model) =>
  window.demo.stations.some(item => item.name === station && item.groups.includes(group)) &&
  /^gpt-/i.test(model) && !(model === 'gpt-5-mini' && group === '低倍率组');
 window.detectionRouteChoiceModel = () => session().routeChoiceModel;

 function defaultForGroup(state, station, group) {
  const key = groupKey(station, group);
  return state.groupDefaults[key] ||
   window.demo.routes.find(route => route.station === station && route.group === group)?.model ||
   state.globalDefaultModel;
 }

 function targetKey(target) {
  return JSON.stringify([target.station, target.group, target.model.trim()]);
 }

 function judgmentLabel(target) {
  return reviewLabel(detectionReviews().get(targetKey(target)));
 }

 function preview(record) {
  const source = window.artworkExamples?.[record.artwork];
  return source
   ? `<iframe class="detection-preview" title="作品 ${record.id} · 鹈鹕骑自行车" sandbox="" srcdoc="${escapeHTML(source)}"></iframe>`
   : '<p class="detection-no-art muted">作品预览不可用</p>';
 }

 function recordTarget(record) {
  return `<div class="detection-target"><strong class="mono">${escapeHTML(record.model)}</strong>
   <small class="muted">${escapeHTML(record.station)} / ${escapeHTML(record.group)} · ${escapeHTML(record.time)}</small></div>`;
 }

 function judgmentControls(record) {
  return `<div class="toolbar"><span>本作品的判断：${record.verdict || '待判断'}</span>
   ${['过关','不过关'].map(value => `<button type="button" class="btn" data-detection-action="judge" data-record="${record.id}" data-verdict="${value}">${value}</button>`).join('')}
  </div>`;
 }

 function currentTasks(state) {
  return state.history.filter(record => ['queued','running','failed'].includes(record.status));
 }

 function taskLine(record) {
  const status = record.status === 'failed' ? record.error || '检测失败' : detectionProgress(record);
  const retry = record.status === 'failed'
   ? `<button class="linkbtn" data-detection-action="retry" data-record="${record.id}" ${activeDetection(session().history,record) ? 'disabled' : ''}>重试</button>`
   : '';
  return `<div class="detection-task"><span>${escapeHTML(record.station)} / ${escapeHTML(record.group)} · ${escapeHTML(record.model)} <span class="tag ${record.status === 'failed' ? 'warn' : 'live'}">${escapeHTML(status)}</span></span>${retry}</div>`;
 }

 window.detectionToolbar = function detectionToolbar() {
  const state = session();
  const tasks = currentTasks(state);
  const returnButton = state.onReturn
   ? `<button class="linkbtn detection-return" data-detection-action="return">${escapeHTML(state.returnLabel || '返回来源')}</button>`
   : '';
  const chooser = state.routeChoiceModel
   ? `<p class="prompt">为 ${escapeHTML(state.routeChoiceModel)} 选择检测分组，倍率排名按该模型计算。</p>`
   : '';
  return `<style>${styles}</style><section class="panel detection-toolbar">
   <div class="toolbar"><div class="prompt"><strong>固定检测题目</strong> · 鹈鹕骑自行车的 SVG 动画</div>
    <button type="button" class="btn" data-detection-action="prompt">查看题目</button>
    <button type="button" class="btn" data-detection-action="default-model">默认检测模型 · ${escapeHTML(state.globalDefaultModel)}</button>${returnButton}</div>
   ${chooser}
   <details><summary>检测任务 · ${tasks.length} 项待处理或超时</summary>
    <div class="detection-tasks">${tasks.length ? tasks.map(taskLine).join('') : '<p class="muted">暂无排队、生成或超时任务。</p>'}</div>
   </details>
  </section>`;
 };

 window.detectionGroupOpen = (station, group) => session().expandedKey === groupKey(station,group);

 window.detectionGroupPanel = function detectionGroupPanel(row) {
  const state = session();
  const key = groupKey(row.station,row.group);
  if (state.expandedKey !== key) return '';
  const model = state.groupSelections[key] || defaultForGroup(state,row.station,row.group);
  const active = activeDetection(state.history,{station:row.station,group:row.group});
  const supported = supportedModels(row.station,row.group);
  const verdict = judgmentLabel({station:row.station,group:row.group,model});
  const disabled = active ? ' disabled' : '';
  return `<div class="detection-inline" data-detection-anchor data-station="${escapeHTML(row.station)}" data-group="${escapeHTML(row.group)}">
   <header><strong>${escapeHTML(row.station)} / ${escapeHTML(row.group)}</strong>
    <span class="tag ${active ? 'live' : ''}">${active ? detectionProgress(active) : '我的判断：' + escapeHTML(verdict)}</span></header>
   <form data-detection-form data-station="${escapeHTML(row.station)}" data-group="${escapeHTML(row.group)}">
    <label class="field">生成模型<input name="model" list="models-${supportedModels(row.station,row.group).length ? btoa(unescape(encodeURIComponent(key))).replace(/=/g,'') : 'empty'}" value="${escapeHTML(model)}" autocomplete="off"${disabled} required>
    <datalist id="models-${btoa(unescape(encodeURIComponent(key))).replace(/=/g,'')}">${options(supported,model)}</datalist>
    <small>当前默认模型：${escapeHTML(defaultForGroup(state,row.station,row.group))}</small></label>
    <button type="button" class="btn group-default" data-detection-action="set-group-default" data-station="${escapeHTML(row.station)}" data-group="${escapeHTML(row.group)}"${disabled}>设为本组默认</button>
    <button type="submit" class="btn primary" data-generate-button${disabled || !model.trim() ? ' disabled' : ''}>${active ? '本组' + detectionProgress(active) : '生成'}</button>
   </form>
  </div>`;
 };

 window.toggleDetectionGroup = function toggleDetectionGroup(station, group, model) {
  const state = session();
  const key = groupKey(station,group);
  state.expandedKey = state.expandedKey === key ? '' : key;
  if (state.expandedKey) {
   state.groupSelections[key] = model || state.groupSelections[key] || defaultForGroup(state,station,group);
  }
  window.render();
  if (state.expandedKey) requestAnimationFrame(() => {
   document.querySelector('[data-detection-anchor]')?.scrollIntoView({block:'nearest',behavior:'smooth'});
  });
 };

 window.expandDetectionGroup = function expandDetectionGroup(station, group, model) {
  const state = session();
  const key = groupKey(station,group);
  state.expandedKey = key;
  state.groupSelections[key] = model || state.groupSelections[key] || defaultForGroup(state,station,group);
  window.render();
  requestAnimationFrame(() => {
   const anchor = [...document.querySelectorAll('[data-detection-anchor]')].find(el =>
    el.dataset.station === station && el.dataset.group === group
   );
   anchor?.scrollIntoView({block:'center',behavior:'smooth'});
  });
 };

 window.openDetectionTarget = function openDetectionTarget({station,group,model}, onReturn, returnLabel='返回来源') {
  const state = session();
  state.expandedKey = groupKey(station,group);
  state.groupSelections[state.expandedKey] = model || defaultForGroup(state,station,group);
  state.routeChoiceModel = '';
  state.returnLabel = onReturn ? returnLabel : '';
  state.onReturn = typeof onReturn === 'function' ? onReturn : null;
  window.navigate('groups');
  requestAnimationFrame(() => {
   const anchor = [...document.querySelectorAll('[data-detection-anchor]')].find(el =>
    el.dataset.station === station && el.dataset.group === group
   );
   anchor?.scrollIntoView({block:'center',behavior:'smooth'});
  });
 };

 window.openRouteDetectionChooser = function openRouteDetectionChooser(model,onReturn,returnLabel) {
  const state = session();
  state.routeChoiceModel = model;
  state.previousDirectoryModel = directoryModel;
  state.expandedKey = '';
  state.returnLabel = returnLabel || '返回路由';
  state.onReturn = typeof onReturn === 'function' ? onReturn : null;
  directoryModel = model;
  passedOnly = false;
  window.navigate('groups');
  window.scrollTo(0,0);
 };

 function runDetection(state, target) {
  const normalized = {...target,model:target.model.trim()};
  if (activeDetection(state.history,normalized) || !normalized.station || !normalized.group || !normalized.model ||
   !window.detectionSupports(normalized.station,normalized.group,normalized.model)) return;
  const record = {...normalized,id:state.nextId++,status:'queued',time:'刚刚'};
  state.history.unshift(record);
  window.render();
  const visible = () => sessions.get(window.demo) === state && currentPage === 'groups';
  setTimeout(() => {
   record.status = 'running';
   if (visible()) window.render();
  },1000);
  setTimeout(() => {
   record.artwork = record.id % 2;
   record.status = 'complete';
   if (!visible()) return;
   window.render();
   notify(`${record.station} / ${record.group} 的检测作品已生成。`);
  },6000);
 }

 document.addEventListener('click', event => {
  const row = event.target.closest('[data-toggle-group]');
  if (row) {
   window.toggleDetectionGroup(row.dataset.toggleGroup,row.dataset.groupName,row.dataset.targetModel || '');
   return;
  }
  const open = event.target.closest('[data-open-group]');
  if (open) {
   window.expandDetectionGroup(open.dataset.openGroup,open.dataset.groupName,open.dataset.targetModel || '');
   return;
  }
  const control = event.target.closest('[data-detection-action]');
  if (!control) return;
  const state = session();
  const record = state.history.find(item => item.id === Number(control.dataset.record));
  switch (control.dataset.detectionAction) {
   case 'default-model':
    showDialog('默认检测模型', `<form class="stack" data-detection-default-form>
     <label class="field">全局默认 GPT 模型<input name="model" list="default-model-list" value="${escapeHTML(state.globalDefaultModel)}" required maxlength="255"></label>
     <datalist id="default-model-list">${options([...new Set([...models,...state.history.map(item=>item.model),'gpt-5.1','gpt-5-mini'])],state.globalDefaultModel)}</datalist>
     <div class="toolbar"><button type="submit" class="btn primary">保存默认模型</button></div>
    </form>`);
    break;
   case 'set-group-default': {
    const station = control.dataset.station, group = control.dataset.group, key = groupKey(station,group);
    const form = control.closest('form');
    const model = form.elements.model.value.trim();
    if (!model || !window.detectionSupports(station,group,model)) {
     notify('该分组不支持此 GPT 模型。');
     break;
    }
    state.groupDefaults[key] = model;
    state.groupSelections[key] = model;
    window.render();
    notify(`${station} / ${group} 的默认模型已更新为 ${model}。`);
    break;
   }
   case 'prompt':
    showDialog('固定题目 · 鹈鹕骑自行车',fixedPrompt.map(line=>`<p>${escapeHTML(line)}</p>`).join(''));
    break;
   case 'return': {
    const callback = state.onReturn;
    state.onReturn = null;
    state.returnLabel = '';
    state.routeChoiceModel = '';
    directoryModel = state.previousDirectoryModel || '';
    if (callback) callback();
    break;
   }
   case 'view':
    if (record?.status === 'complete') {
     showDialog('作品预览',`${recordTarget(record)}${preview(record)}${judgmentControls(record)}<button class="linkbtn" data-detection-action="history" data-record="${record.id}">查看历史</button>`);
    }
    break;
   case 'history':
    if (record) {
     const works=state.history.filter(item=>item.status==='complete' && targetKey(item)===targetKey(record));
     const entries=works.map(item=>`<div class="route-line"><span>${escapeHTML(item.time)} · ${escapeHTML(item.verdict||'待判断')}</span><button class="linkbtn" data-detection-action="view" data-record="${item.id}">查看作品</button></div>`);
     showDialog('历史作品',`<p>${escapeHTML(record.station)} / ${escapeHTML(record.group)} · ${escapeHTML(record.model)}</p>${entries.join('')}`);
    }
    break;
   case 'judge':
    if (record?.status === 'complete' && ['过关','不过关'].includes(control.dataset.verdict)) {
     record.verdict=control.dataset.verdict;
     closeDialog();
     window.render();
     notify(`已将这份作品标记为「${record.verdict}」。`);
    }
    break;
   case 'retry':
    if (record?.status === 'failed' && !activeDetection(state.history,record)) {
     state.expandedKey = groupKey(record.station,record.group);
     state.groupSelections[state.expandedKey] = state.groupSelections[state.expandedKey] || defaultForGroup(state,record.station,record.group);
     runDetection(state,record);
    }
    break;
  }
 });

 document.addEventListener('input', event => {
  const input = event.target.closest('[data-detection-form] input[name="model"]');
  if (!input) return;
  const {station,group} = input.form.dataset;
  const key = groupKey(station,group);
  session().groupSelections[key] = input.value;
  input.form.querySelector('[data-generate-button]').disabled =
   !input.value.trim() || !window.detectionSupports(station,group,input.value.trim()) ||
   !!activeDetection(session().history,{station,group});
 });

 document.addEventListener('submit', event => {
  if (event.target.matches('[data-detection-default-form]')) {
   event.preventDefault();
   const state = session();
   state.globalDefaultModel = event.target.elements.model.value.trim();
   closeDialog();
   window.render();
   notify(`默认检测模型已设为 ${state.globalDefaultModel}`);
   return;
  }
  if (!event.target.matches('[data-detection-form]')) return;
  event.preventDefault();
  const form = event.target;
  const {station,group} = form.dataset;
  const target = {station,group,model:form.elements.model.value};
  session().groupSelections[groupKey(station,group)] = target.model;
  runDetection(session(),target);
 });

 document.addEventListener('click', event => {
  if (event.target.closest('[data-go]')) {
   const state = sessions.get(window.demo);
   if (state?.onReturn) {
    state.onReturn = null;
    state.returnLabel = '';
    state.routeChoiceModel = '';
    directoryModel = state.previousDirectoryModel || '';
   }
  }
 }, true);
})();
