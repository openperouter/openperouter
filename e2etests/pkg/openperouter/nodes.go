// SPDX-License-Identifier:Apache-2.0

package openperouter

import (
	"errors"

	. "github.com/onsi/ginkgo/v2"
)

func FirstRouter(routers Routers) (RouterExecutor, error) {
	GinkgoHelper()
	for router := range routers.GetExecutors() {
		return router, nil
	}
	return nil, errors.New("no routers found")
}

func FirstRouterNode(routers Routers) string {
	GinkgoHelper()
	router, err := FirstRouter(routers)
	if err != nil {
		Fail("no routers found")
	}
	return router.NodeName()
}
