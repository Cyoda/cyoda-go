package postgres_test

import (
	"testing"
	"time"

	spi "github.com/cyoda/cyoda-go-spi"
)

const dataBytesPad = "R(IgP.58$waM Dx3}A5id]NoDCD$-Bwb2D!c4._dsd~c6lC1/#MX=lPq,2,^Ymk].,y]E9fz1^Wu_~vL4%;NU:yv D8Fn*][y#VV,dBZ-_dz;s)t6i%_}Ax;Q:/a2H9u(_Z,0 t1sA?-+*q6{Dd@W_[XL_gE~JKC5BjfiO+XslIVUg!V%i#l6p.8ODnxr1YhNg;a}3CcCySEU5,~2-c=:5c!$Dy~)p%=2HmQbGnJJnmU1(gQB/E]b(6V+;EwZsMa)~3]Y.N^xl,.Cp*zkCUZp(Rr2bi~Mw_s? ?eIFKRVV?biq{,gvrrOle} R[_NpF0JwSQrO*]wJ)_c(Kiul(?O6jNFlB*^BL0OFYe]1UO5VeUN3w-l_g9oMa$oFDBl{o5yozIIo{6Ogb+-8%thX-anZfuKjL5L$)#rdxnFpXo[mfqM-*[{LfcCfzJi_JJC@Blt.8TM,pJ;^WWTSonN;}lQaS-Eo+~_aWm3?UG^fgI53_g-4?6ByrVh D#1)CHt[R]QRhjy(zW*Ld AW!o,$4@ceo.9c0r/*$j#cGJ;#vU;anmm_vV7{KP};)wWTg2b(G.y@sx;V-F!Lg=MiKR*%K4ew3yVp4Q+ bP3{?0P%ljfw/AY!4[CD=}fhaWkS-Zin[g5V-t 1Pa)xakNDP(B-l~$RJ,v)n3,~t!pAP45sn-zr).O#wwa/Aj@{;Z7{:0nV5+^!Zu!A~x[2zr+[I.f@$l=C0=T@yiWJ}Bsh0-mT7h V7;Fi;M]2ItI%4CV,ULz@j}ma!aeqiIJ:%v7;/GVm$/it*dy/zW9h*qch*f%D+zo3fiYJ=V[4[S}h6!URR4unzeOanINdyp.MXFH{CbE.!*4r%jP*WMczd.5wVdek7_[xb5hq.]ObKFBA9ox[kZzU#TDBxS^-H(wgQK7$mBE?H!QFjP3LYD.@QjY%5xq=ih#@ffH]]Ws2}/@:Ht_0?Z?2%Ii*JgWMTHa2FG@L;8,vMoFQ?E4^Qy5D!iLgpKmExHhoQhwO~mM2f,/aqr;y[9NQ$5!/[:?DlUZvx:pM0sQ)IFm$?o1motip:,B!PTopp)I5j96uwK[HRG! )gf)ru#vzn7{r?,VDSgc(ROX0+GM-iNahI=)!#KJb#W;3C]v kcZ{.e25~u-Y9Jg0ZB?w; Jz*;[[2Ft6AYm#A-Pm;o-#)_k!0-:0}=[n5mQ,4]R_Ug@B2%(Ev1zk%^CLLAxi7iv@9rx6O9tS1SCWhvQ]k0h;k1j3q b z2LIQaTdDNgT9Mz$XAL2*G_b?2sG$N_~1^PhjW9Gb~#LxP^5l;.yO}9NTx*ZV:g1?k.@-b+r NB%siH-=4mMd;jif0SQgY0/={H?};T0ij9ni b.v{8erW}X[5?TH,p!R#bo+.9qPQRgcL@?G(WOc(Z,(%n2pACn*cKcj=ri{:wCPqsROgS)FsJLNmofi!GuDKRzv@eM~qjB;pOt#Q}izL~)+!8(1?ymc=m_RG{;OWeb3j-Cg?i!h8QzNvI$-u-/,[D+n5QTJ[S~b9qulUTw4zP{Sil^@}B?B#Qw/M6D3{~2jv0z}7GM8E#AFO]R!;t_i($t8f+eN/tUOFo2sg%=H*31wtlr4e@*:SHr~O;W-#= rP[C9ax=WydMfqq%f~78v.$%Y34z-P) iQTBw1ND$JX6w^,kTT!NgC7y@d?yA-f2U%Wr%eJ?/UWw[C;b2eF:Y,*$?Jfy7P(#GxL/M#9F:eBCn7j1V{R/o?@5,1_VyxZ.juTh(jW+KurShggsxj(7BTQgcZJ[?+Z-2e)R_6yZK=JT^HDzw1R]{Q~?-JewRkZ%ytWcmSs ?lL;ma7Cl+]N*v4g+HGoUQ=NO3@]fa,,yPbx%:R[gAPZ(w%9-*diE@V^^_,d0j%1zi.M^QX/C6F by?rfMJ~F24YW{,Y;x:uZdu%]IrG6F*WSk8F[,I(yLz;)#myit8G_9C2m]oT{]/jI}u1y:D)[OE)!BMqrv_E@v[J @K-5q,-AUpubS[S]Nzo;1urh}vEI=fhy_k)+KJVi0KQk_#heaMj9G;ma-J_orl:RE4uEDo1U/F]%=!2XZdO]Q],Pi6ZHu6q*tc@BB EVg_FBdK!WE!Za4kf ,vpy$JY{XY+m[2*8uC CN%=)^+3[rrJ#1Y;.}(%_,9{)5}8Vi~!m(y}-hgnB}F66td;4a8q=Sx3G#OtBg-GnwBprn]GaKqP^#IQl0}rdD#X,)#umlw1!7JZ0d}F+e=cfywa+TmuAn4.V~SDv3_r; o}O[#l_%j2BnL@ O,c}#h3vdGN{;;;UQlGIbA~H2CIHBE?rqC*B/b8Zil[_:gdXayHe/5Eqp0PC(X,@LXbcWmMHoSI4TdFksH]L4Zd^XPHZGOLckg!2fEgYpst6%*w~xL2f rW}$OeJ3j?mqv06utoy8;CvQmVm(Q_TV6#=TRUK*get#oVj8nJ2T_t5NToIX9?EFY$tu,t,=^vr$PXwEi*aHfmp(zfuGdl(AZMRcv,iSUdJn);;-{-34[;8X;tZ3JjadSRaCU uXGuK*e~bL4#$Z}rV)^Cbo9_EGu./sR I;o^(^n}o)L9r1JhI%#pCXpcohgn 1BlU@lGO33*bjt$(.)k}g~WpStMyt:(Y"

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

	// A statement that evaluates the document returns the stored column, not
	// the value it evaluated: the same bytes, current and at an instant.
	dataLeaf := spi.Filter{Op: spi.FilterEq, Source: spi.SourceData, Path: "bb", Value: "<>&", Declared: []spi.DataType{spi.String}}
	dataSort := []spi.OrderSpec{{Path: "a", Source: spi.SourceData, Kind: spi.OrderNumeric}}
	for name, pit := range map[string]*time.Time{"current": nil, "asAt": &asAt} {
		found, err := store.Search(ctx, dataLeaf, spi.SearchOptions{
			ModelName: orderModel.EntityName, ModelVersion: orderModel.ModelVersion, Limit: 10, PointInTime: pit,
		})
		if err != nil || len(found) != 1 {
			t.Fatalf("Search data leaf %s: %v (len %d)", name, err, len(found))
		}
		check("Search data leaf "+name, found[0].Data)

		it, err := store.Iterate(ctx, orderModel, spi.Filter{}, spi.IterateOptions{OrderBy: dataSort, PointInTime: pit})
		if err != nil {
			t.Fatalf("Iterate data sort %s: %v", name, err)
		}
		var n int
		for it.Next() {
			n++
			check("Iterate data sort "+name, it.Entity().Data)
		}
		if err := it.Err(); err != nil {
			t.Fatalf("Iterate data sort %s: %v", name, err)
		}
		it.Close()
		if n != 1 {
			t.Fatalf("Iterate data sort %s: %d entities, want 1", name, n)
		}
	}
}
