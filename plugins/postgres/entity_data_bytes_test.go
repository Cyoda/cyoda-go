package postgres_test

import (
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

const dataBytesPad = "W*3,I+2BG-uA; hbcTEKByjOZfQOAwh,:JCZmE+,CleeCb+u++B(Ww,v:kjF1EOR{a0hmgyjpsf#nab*Djc-6EMDAP0i(,prvp6bO_{sUk8pA)^ {+;V3XPmlk^3P}Yj,-_%s:Q@%@{p?;CVX{/Al*k}MX?x,]ee~}=*beJ2f;HzTmxuf~j5jUp dAAXGq]F0}^RCfv#_7F@;Vs)R/nwi bAM8Y0#pt5L0u[G;1dJwm_4;:*0_X 0hofsB5%R$A8HLKi [:!a,ntg:!6yZN1PXFduW(axk4fX~Yj9hR#uu91g)!5ILMUXv_GekN$pg{y20pf9RqILl7B]dh$(%:vR@1mnV$*#~I_ZkdGXsNI?M^C$F:0gAJL:{fVOQ-]io?G##AS(]LKzzZ.8me+g+UK^_ZcvNK:M6=;oW[YU0rB_~4MfIrkc~X5q#vPa9: [H6cf3IL)AJ)CUj}?8((2pn8^Ff@q}p1YpA*w@TH{p(CL4L4/.OM34t07u CjM/!bZ.P_kiOBYr@YYP3]$}s{Q!2MU[lS4PT%[g89ho{Gh#r~s.Q!mfKRYw3)s#7)p~cG7zlK:)1pv0?+PRAc5$)u0+#P2;K lC9S w#VdF~0/7L!,4}eJEFR/$-2H+4pNrslk?]:nDUn1pzv};-[$FpSM41m]-ecyv?00}}([PL1Y P;CBd0.;S=YQLdk^@yzo8N]Z~z$ft_dr_a8e%Iob.elF8+%lpXsC!n/V836X=cfh]Xv}R?ZUCMuBL-Kw$sI_Sn_6y_4k=xRr-pN.c71OlgfzTgTTIU^UTSS@[KT:m3IOn9.A)b~7Y]4QF2FRknuUDsmU+fbrU}WVRBj0Y-Y4R9F,f}N3D/T@9s$?9J){M#-8}eq{XT1L)n41Q8L#ZW/-7XL$~ /:4rZf*:tOr:dM{r,0m,RX_eFk6f?]-@o0yvqaSoI=E.1)_t#Z(R{/GI.@2_)s-8*Io,k2-pUHW+[:TDw}jsVHXtA1*pBtiE8%jH?,V(^y1^=Jknd-#Z?wsdk^EUFTOIg(9:mO (_cgcopF@gZ*%6/}!}$=@5y=wH65gG]]UKbzKoPPpBA zH2%F,.XZ5z)tRlwc.Ncps7lL{4h$=aAQC:3C:Ai,,j#tgCBfjOZ-ZX?YZY8UmrQq^+Hk/rW.k=yLzgp^tO/#]+Ml7Oxzd~4veT^W1=(tv+QV/g~:kFcE8l*(Mn#E-+BnCTW./1e*k0t2?P}qHfgj@D%{3XL1[z$.{kWBeqULr b^]UP~4{X@2()I}M9fa[1SIKHU#^rJ!ea1tuI72~(s6[T%L5(_d4hCc!=sqn#4;H4}FyG{yb5y]c4wpe$%Uqt?d$E/nnVTI=**v rPs[b(6A*%ms4l[Ahb4L.ogysqEzJM5* zTjyOp}#/qA[+zuSP0pZ*0OzA23afMw^8T#KYA!6L9M/d4x1@.n[IeUvp/n?6,C{c+lk#ZDPrRBW!l(Sg.4})w82~nn*[H@A03HI2ErKTg%5W-S5sq#@Eiy4}XmXn+8YndIGBYcP0as%U-!oLxv1u#n;A5U+;#xM}P)vRS2#jAc@9FM9xSJ TS.nBp50sKI0}7SNOf~%MD$:% vl);s^(Ppm)NfuAOJfJQ[RjeR4X2imaSaeZA4%0U]vjY*-p0i(kjG?E:{tys2JjiJRHn:PpJoNjs}CBOkt,0=o?%1sma$enGu bvb/]obg=dq{G89v/p3Xyh@mc?ey4Ysc*7 K,[XcP$}!D#eF,:w(@b{=aAS Gm%(p:VM p_0[XrGQ*Lt4He%HM6#H1?MozXgnz[q_+Mc:n9,^Q72Jg+uP}lZRNz;JUh8D@6L+wp*S{,G;F^DO6d^qy]T5+I(P*5Nzly5A?t}-Ko#BvSTNk8nlcN*]F1*au_o*7Aj.m(2gC{d+8)8g@:xZEwQeq{]A9Y6Y)Se[LufB]R8u-1]R 2]u%(}MZOf48Tr^MrOhH-QSa)z5lsLST~{nvZ:c6U1*2#M;V_U:^JN$%l.3E/p#WS%bvBnu$Z!8AatsQr0~HWw93ni2R?_+Oi%ncXW7[5y/ALA4*ldQ!y +RQ_T({/h10/3g?{t[%PhbPnmR_NaKfB] M?q?G0Tia{y7{.,s:d2WM%Zp.:[UvijQzZ*7tM[3$x/%/*f2:9U7 u9DlmjV:j;WnFu2djibz#eO]f.hTBWsF%_.p}5MZ^!LW{YBh.-:9:wwTsK7Lr$RLlKy{MIg8vrAXhG=G8M%9Td.snqFP/#T!bHbE6(66d9Ufy0x~MR!tfG($]wDpnvz_Lc#e_H5:BSZUHF+0rz@B+^L;U)Xaui:6@-+4S~E+j!Ohto%:]XNV]5j~%*dU26:(oLmhC#IF~SFb?lD/maD^eiGFRb9T-A7oA-cXO#iIA aCT$)6HCd!H#GBjn3~17M_ReyzS;in[xtY[+ g!,:ssUy$EpE^7/r6U.#HK~~CB5k$SJ)YZL}KLMger/y/fWpi.$}$1rcMmdsJ!Ddi2R4o^EcD@J*es2jZ6=BdR-YDeG4xl^,-a~$rREpPCG7;~( XWiqMM)v! Way}F4C.5ctUIEsX.8,k%]ADc=P{8yT*$w1J/fuyY--S+:}t2Qxh6 9G-W(995jRm(hl~PMP?ES;"

// dataBytesIn is the stored document. Its pad is deterministic pseudo-random
// printable text (about 2.6 KB, not compressible by pglz), so PostgreSQL
// stores the document out of line (TOAST). It has nested objects; keys of
// mixed lengths, unsorted in the input; a nested object whose keys sort
// differently by PostgreSQL jsonb order (shorter first: "zz" before "ccc")
// than alphabetically; strings containing <, > and &; a non-ASCII string; and
// U+2028.
const dataBytesIn = `{"ccc":{"zz":"a<b>&c","ccc":"q","a":[1,2,{"bb":"x&y","a":"<t>"}],"bb":null},"bb":"<>&","a":1.50,"uni":"héllo € 😀 café","ls":"x\u2028y","pad":"` + dataBytesPad + `","nest":{"ccc":3,"a":{"bb":true,"a":false}}}`

// dataBytesWant is the exact byte string every read path returns for
// dataBytesIn. Captured from the codec as it stood before the metadata moved
// into columns; it must not change. Nested objects keep PostgreSQL jsonb key
// order; only the top level is alphabetical.
const dataBytesWant = `{"a":1.50,"bb":"\u003c\u003e\u0026","ccc":{"a":[1,2,{"a":"\u003ct\u003e","bb":"x\u0026y"}],"bb":null,"zz":"a\u003cb\u003e\u0026c","ccc":"q"},"ls":"x\u2028y","nest":{"a":{"a":false,"bb":true},"ccc":3},"pad":"` + dataBytesPad + `","uni":"héllo € 😀 café"}`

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
