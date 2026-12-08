package postgres_test

import (
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

const dataBytesPad = "w0 w1 w2 w3 w4 w5 w6 w7 w8 w9 w10 w11 w12 w13 w14 w15 w16 w17 w18 w19 w20 w21 w22 w23 w24 w25 w26 w27 w28 w29 w30 w31 w32 w33 w34 w35 w36 w37 w38 w39 w40 w41 w42 w43 w44 w45 w46 w47 w48 w49 w50 w51 w52 w53 w54 w55 w56 w57 w58 w59 w60 w61 w62 w63 w64 w65 w66 w67 w68 w69 w70 w71 w72 w73 w74 w75 w76 w77 w78 w79 w80 w81 w82 w83 w84 w85 w86 w87 w88 w89 w90 w91 w92 w93 w94 w95 w96 w97 w98 w99 w100 w101 w102 w103 w104 w105 w106 w107 w108 w109 w110 w111 w112 w113 w114 w115 w116 w117 w118 w119 w120 w121 w122 w123 w124 w125 w126 w127 w128 w129 w130 w131 w132 w133 w134 w135 w136 w137 w138 w139 w140 w141 w142 w143 w144 w145 w146 w147 w148 w149 w150 w151 w152 w153 w154 w155 w156 w157 w158 w159 w160 w161 w162 w163 w164 w165 w166 w167 w168 w169 w170 w171 w172 w173 w174 w175 w176 w177 w178 w179 w180 w181 w182 w183 w184 w185 w186 w187 w188 w189 w190 w191 w192 w193 w194 w195 w196 w197 w198 w199 w200 w201 w202 w203 w204 w205 w206 w207 w208 w209 w210 w211 w212 w213 w214 w215 w216 w217 w218 w219 w220 w221 w222 w223 w224 w225 w226 w227 w228 w229 w230 w231 w232 w233 w234 w235 w236 w237 w238 w239 w240 w241 w242 w243 w244 w245 w246 w247 w248 w249 w250 w251 w252 w253 w254 w255 w256 w257 w258 w259 w260 w261 w262 w263 w264 w265 w266 w267 w268 w269 w270 w271 w272 w273 w274 w275 w276 w277 w278 w279 w280 w281 w282 w283 w284 w285 w286 w287 w288 w289 w290 w291 w292 w293 w294 w295 w296 w297 w298 w299 w300 w301 w302 w303 w304 w305 w306 w307 w308 w309 w310 w311 w312 w313 w314 w315 w316 w317 w318 w319 w320 w321 w322 w323 w324 w325 w326 w327 w328 w329 w330 w331 w332 w333 w334 w335 w336 w337 w338 w339 w340 w341 w342 w343 w344 w345 w346 w347 w348 w349 w350 w351 w352 w353 w354 w355 w356 w357 w358 w359 w360 w361 w362 w363 w364 w365 w366 w367 w368 w369 w370 w371 w372 w373 w374 w375 w376 w377 w378 w379 w380 w381 w382 w383 w384 w385 w386 w387 w388 w389 w390 w391 w392 w393 w394 w395 w396 w397 w398 w399 w400 w401 w402 w403 w404 w405 w406 w407 w408 w409 w410 w411 w412 w413 w414 w415 w416 w417 w418 w419 w420 w421 w422 w423 w424 w425 w426 w427 w428 w429 w430 w431 w432 w433 w434 w435 w436 w437 w438 w439 w440 w441 w442 w443 w444 w445 w446 w447 w448 w449 w450 w451 w452 w453 w454 w455 w456 w457 w458 w459 w460 w461 w462 w463 w464 w465 w466 w467 w468 w469 w470 w471 w472 w473 w474 w475 w476 w477 w478 w479 w480 w481 w482 w483 w484 w485 w486 w487 w488 w489 w490 w491 w492 w493 w494 w495 w496 w497 w498 w499 w500 w501 w502 w503 w504 w505 w506 w507 w508 w509 w510 w511 w512 w513 w514 w515 w516 w517 w518 w519"

// dataBytesIn is the stored document: over 2 KB (so PostgreSQL may TOAST it),
// nested objects, keys of mixed lengths and unsorted at top level and nested,
// and strings containing <, > and &.
const dataBytesIn = `{"ccc":{"zz":"a<b>&c","a":[1,2,{"bb":"x&y","a":"<t>"}],"bb":null},"bb":"<>&","a":1.50,"pad":"` + dataBytesPad + `","nest":{"ccc":3,"a":{"bb":true,"a":false}}}`

// dataBytesWant is the exact byte string every read path returns for
// dataBytesIn. Captured from the codec as it stood before the metadata moved
// into columns; it must not change.
const dataBytesWant = `{"a":1.50,"bb":"\u003c\u003e\u0026","ccc":{"a":[1,2,{"a":"\u003ct\u003e","bb":"x\u0026y"}],"bb":null,"zz":"a\u003cb\u003e\u0026c"},"nest":{"a":{"a":false,"bb":true},"ccc":3},"pad":"` + dataBytesPad + `"}`

func TestEntityData_BytesUnchanged(t *testing.T) {
	factory := setupEntityTest(t)
	ctx := ctxWithTenant("entity-tenant")
	lockModels(t, factory, ctx, orderModel)
	store, err := factory.EntityStore(ctx)
	if err != nil {
		t.Fatalf("EntityStore: %v", err)
	}

	ent := makeEntity("ent-bytes")
	ent.Data = []byte(dataBytesIn)
	if len(ent.Data) <= 2048 {
		t.Fatalf("document is %d bytes, want over 2048", len(ent.Data))
	}
	if _, err := store.Save(ctx, ent); err != nil {
		t.Fatalf("Save: %v", err)
	}
	asAt := dbNow(t, ctx, factory.Pool())

	check := func(name string, data []byte) {
		t.Helper()
		if string(data) != dataBytesWant {
			t.Errorf("%s: data bytes changed\n got: %s\nwant: %s", name, data, dataBytesWant)
		}
	}

	got, err := store.Get(ctx, "ent-bytes")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	check("Get", got.Data)

	at, err := store.GetAsAt(ctx, "ent-bytes", asAt)
	if err != nil {
		t.Fatalf("GetAsAt: %v", err)
	}
	check("GetAsAt", at.Data)

	page, err := store.GetPage(ctx, orderModel, 10, 0, nil)
	if err != nil || len(page) != 1 {
		t.Fatalf("GetPage: %v (len %d)", err, len(page))
	}
	check("GetPage", page[0].Data)

	found, err := store.Search(ctx, spi.Filter{}, spi.SearchOptions{
		ModelName: orderModel.EntityName, ModelVersion: orderModel.ModelVersion, Limit: 10,
	})
	if err != nil || len(found) != 1 {
		t.Fatalf("Search: %v (len %d)", err, len(found))
	}
	check("Search", found[0].Data)
}
